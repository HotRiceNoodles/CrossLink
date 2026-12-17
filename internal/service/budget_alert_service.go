package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"gorm.io/datatypes"
)

// Statuses of one dispatch attempt: how the channels of a firing did overall
// (BudgetAlertEvent.Status) and per channel (ChannelResult.Status, which
// only ever uses sent / failed).
const (
	ChannelStatusSent    = "sent"
	ChannelStatusPartial = "partial"
	ChannelStatusFailed  = "failed"
)

// Levels of a firing by how much of the budget is used. The first three are
// the suggested-action tiers below; a firing under 80% means the rule's own
// threshold sat lower than that.
const (
	AlertLevelBudgetExhausted = "budget_exhausted"
	AlertLevelBudgetCritical  = "budget_critical"
	AlertLevelBudgetWarning   = "budget_warning"
	AlertLevelThreshold       = "threshold"
)

// alertChannelTimeout bounds each channel's send, independently of the
// others (a slow IM bot must not eat the webhook's window).
const alertChannelTimeout = 10 * time.Second

// AlertPayload is the struct form of the JSON a budget alert delivers. The
// shape is frozen (webhook consumers parse it): the nine keys of the old
// map, plus alert_id and org_id. Period rides along for the mail / IM
// senders only (json:"-") so the webhook body stays byte-compatible.
type AlertPayload struct {
	Scope           string  `json:"scope"`
	TargetID        string  `json:"target_id"`
	Spent           float64 `json:"spent"`
	Budget          float64 `json:"budget"`
	UsagePct        float64 `json:"usage_pct"`
	Threshold       int16   `json:"threshold"`
	TriggeredAt     string  `json:"triggered_at"`
	SuggestedAction string  `json:"suggested_action"`
	ActionType      string  `json:"action_type"`
	AlertID         int64   `json:"alert_id"`
	OrgID           *int64  `json:"org_id"`
	Period          string  `json:"-"`
}

// AlertSender delivers one alert to its channels and reports how each went.
// The commercial build installs a multi-channel implementation
// (InstallBudgetAlertSender); the default only speaks webhook.
type AlertSender func(ctx context.Context, alert model.BudgetAlert, payload AlertPayload, channels []model.AlertChannel) []model.ChannelResult

type BudgetAlertService struct {
	alertRepo *repository.BudgetAlertRepo
	eventRepo *repository.BudgetAlertEventRepo
	client    *http.Client
	sem       chan struct{}
	// senderMu guards alertSender: installs happen at startup, sends run on
	// their own goroutines.
	senderMu    sync.RWMutex
	alertSender AlertSender
}

func NewBudgetAlertService(alertRepo *repository.BudgetAlertRepo, eventRepo *repository.BudgetAlertEventRepo) *BudgetAlertService {
	return &BudgetAlertService{
		alertRepo: alertRepo,
		eventRepo: eventRepo,
		client: &http.Client{
			Timeout: alertChannelTimeout,
			Transport: &http.Transport{
				DialContext: guardrail.NewSSRFSafeDialer(alertChannelTimeout),
			},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				if isInternalIP(req.URL.Hostname()) {
					return fmt.Errorf("redirect to internal host blocked")
				}
				return nil
			},
		},
		sem: make(chan struct{}, 16),
	}
}

// SetAlertSender installs a custom sender. A nil fn is ignored so a caller
// can pass an optional hook straight through.
func (s *BudgetAlertService) SetAlertSender(fn AlertSender) {
	if fn == nil {
		return
	}
	s.senderMu.Lock()
	defer s.senderMu.Unlock()
	s.alertSender = fn
}

func (s *BudgetAlertService) currentSender() AlertSender {
	s.senderMu.RLock()
	defer s.senderMu.RUnlock()
	if s.alertSender != nil {
		return s.alertSender
	}
	return s.defaultAlertSender
}

func (s *BudgetAlertService) CheckAndAlert(ctx context.Context, scope, targetID, periodType string, spent, budget float64) {
	if budget <= 0 {
		return
	}
	pct := spent / budget * 100
	id, _ := strconv.ParseInt(targetID, 10, 64)
	if id == 0 {
		return
	}

	alerts, err := s.alertRepo.ListByTarget(ctx, scope, id)
	if err != nil {
		return
	}

	currentPeriod := PeriodKey(periodType)
	for _, alert := range alerts {
		if pct < float64(alert.ThresholdPct) {
			continue
		}
		if alert.LastTriggeredAt != nil {
			triggeredPeriod := periodKeyAt(periodType, *alert.LastTriggeredAt)
			if triggeredPeriod == currentPeriod {
				continue
			}
		}
		// Acquire semaphore slot (bounded concurrency)
		select {
		case s.sem <- struct{}{}:
		default:
			slog.Warn("budget alert webhook skipped: concurrency limit reached", "alert_id", alert.ID)
			continue
		}
		go func(a model.BudgetAlert) {
			defer func() {
				<-s.sem
				if r := recover(); r != nil {
					slog.Warn("budget alert goroutine panic", "error", r)
				}
			}()
			s.dispatchAlert(a, scope, id, periodType, targetID, spent, budget, pct)
		}(alert)
	}
}

func periodKeyAt(period string, t time.Time) string {
	utc := t.UTC()
	switch period {
	case "daily":
		return utc.Format("2006-01-02")
	case "weekly":
		y, w := utc.ISOWeek()
		return fmt.Sprintf("%d-W%02d", y, w)
	case "monthly":
		return utc.Format("2006-01")
	default:
		return utc.Format("2006-01")
	}
}

// dispatchAlert sends one firing through the alert's channels and leaves the
// event row behind it. MarkTriggered only when at least one channel went
// out: a failed send stays unmarked so the next request fires again — that
// retry-on-next-request semantics is what makes the alert arrive eventually.
func (s *BudgetAlertService) dispatchAlert(alert model.BudgetAlert, scope string, targetID int64, periodType, targetIDStr string, spent, budget, pct float64) {
	channels := AlertChannels(alert)
	if len(channels) == 0 {
		return // nothing to deliver: no send, no event
	}
	started := time.Now()
	payload := buildAlertPayload(alert, scope, targetIDStr, periodType, spent, budget, pct)

	// The overall window sits above the per-channel timeout so a channel's
	// own deadline fires first; a sender that hangs cannot pin a semaphore
	// slot forever.
	ctx, cancel := context.WithTimeout(context.Background(), alertChannelTimeout+5*time.Second)
	defer cancel()
	results := s.currentSender()(ctx, alert, payload, channels)

	sent := 0
	for _, r := range results {
		if r.Status == ChannelStatusSent {
			sent++
		}
	}
	status := ChannelStatusFailed
	switch {
	case len(results) > 0 && sent == len(results):
		status = ChannelStatusSent
	case sent > 0:
		status = ChannelStatusPartial
	}
	s.recordAlertEvent(alert, payload, periodType, results, status, time.Since(started))

	if sent > 0 {
		alertCtx, alertCancel := context.WithTimeout(context.Background(), alertChannelTimeout)
		defer alertCancel()
		// A missed mark only costs one repeated firing on the next request.
		_ = s.alertRepo.MarkTriggered(alertCtx, alert.ID)
	}
}

// AlertChannels resolves where an alert goes: the channels column when it
// holds any, else the legacy single webhook (pre-channels rows), else
// nothing.
func AlertChannels(alert model.BudgetAlert) []model.AlertChannel {
	var channels []model.AlertChannel
	if len(alert.Channels) > 0 {
		if err := json.Unmarshal(alert.Channels, &channels); err != nil {
			slog.Warn("budget alert channels parse failed", "alert_id", alert.ID, "error", err)
			channels = nil
		}
	}
	if len(channels) == 0 && alert.WebhookURL != "" {
		return []model.AlertChannel{{Type: "webhook", URL: alert.WebhookURL}}
	}
	return channels
}

func buildAlertPayload(alert model.BudgetAlert, scope, targetID, periodType string, spent, budget, pct float64) AlertPayload {
	suggestedAction, actionType := alertSuggestion(pct)
	return AlertPayload{
		Scope:           scope,
		TargetID:        targetID,
		Spent:           spent,
		Budget:          budget,
		UsagePct:        pct,
		Threshold:       alert.ThresholdPct,
		TriggeredAt:     time.Now().Format(time.RFC3339),
		SuggestedAction: suggestedAction,
		ActionType:      actionType,
		AlertID:         alert.ID,
		OrgID:           alert.OrgID,
		Period:          periodType,
	}
}

// alertSuggestion is the usage-level action advice; its boundaries are the
// same as alertLevel's.
func alertSuggestion(pct float64) (string, string) {
	if pct >= 100 {
		return "Budget exhausted. New requests will be rejected. Consider requesting additional budget or investigating unusual usage.", "budget_exhausted"
	}
	if pct >= 90 {
		return fmt.Sprintf("Budget usage at %.1f%%, nearing exhaustion. Consider requesting additional budget immediately.", pct), "budget_critical"
	}
	if pct >= 80 {
		return fmt.Sprintf("Budget usage at %.1f%%. Monitor spending trends and consider adjusting the budget.", pct), "budget_warning"
	}
	return "", ""
}

func alertLevel(pct float64) string {
	switch {
	case pct >= 100:
		return AlertLevelBudgetExhausted
	case pct >= 90:
		return AlertLevelBudgetCritical
	case pct >= 80:
		return AlertLevelBudgetWarning
	default:
		return AlertLevelThreshold
	}
}

// defaultAlertSender is the webhook-only sender. Mail and IM need the
// commercial build's notifiers; there they report failed / "unsupported
// channel" instead of being dropped silently, so the event row shows why
// nothing went out.
func (s *BudgetAlertService) defaultAlertSender(ctx context.Context, alert model.BudgetAlert, payload AlertPayload, channels []model.AlertChannel) []model.ChannelResult {
	return sendAlertChannels(ctx, channels, func(cctx context.Context, ch model.AlertChannel) model.ChannelResult {
		if ch.Type == "webhook" {
			return postAlertWebhook(cctx, s.client, ch, payload)
		}
		return model.ChannelResult{
			Type:   ch.Type,
			Target: channelTarget(ch),
			Status: ChannelStatusFailed,
			Error:  "unsupported channel",
		}
	})
}

// sendAlertChannels runs one send attempt per channel, concurrently, and
// collects the results in the channels' order. Each attempt gets its own
// timeout window; a panicking send becomes a failed result, not a lost
// goroutine.
func sendAlertChannels(ctx context.Context, channels []model.AlertChannel, send func(ctx context.Context, ch model.AlertChannel) model.ChannelResult) []model.ChannelResult {
	results := make([]model.ChannelResult, len(channels))
	var wg sync.WaitGroup
	for i := range channels {
		ch := channels[i]
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					results[idx] = model.ChannelResult{
						Type:   ch.Type,
						Target: channelTarget(ch),
						Status: ChannelStatusFailed,
						Error:  fmt.Sprintf("send panicked: %v", r),
					}
				}
			}()
			cctx, cancel := context.WithTimeout(ctx, alertChannelTimeout)
			defer cancel()
			results[idx] = send(cctx, ch)
		}(i)
	}
	wg.Wait()
	return results
}

// postAlertWebhook delivers the payload JSON to one webhook URL. The client
// owns the outbound policy (SSRF-safe dialer), the context owns the deadline.
func postAlertWebhook(ctx context.Context, client *http.Client, ch model.AlertChannel, payload AlertPayload) model.ChannelResult {
	result := model.ChannelResult{Type: ch.Type, Target: maskChannelTarget(ch.URL), Status: ChannelStatusFailed}
	body, err := json.Marshal(payload)
	if err != nil {
		result.Error = "payload encode failed: " + err.Error()
		return result
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.URL, bytes.NewReader(body))
	if err != nil {
		result.Error = "request build failed: " + err.Error()
		return result
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		result.Error = sendErrorText("webhook send", err)
		slog.Warn("budget alert webhook failed", "alert_id", payload.AlertID, "target", result.Target, "error", result.Error)
		return result
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		result.Error = fmt.Sprintf("webhook returned status %d", resp.StatusCode)
		slog.Warn("budget alert webhook returned non-success", "alert_id", payload.AlertID, "status", resp.StatusCode, "target", result.Target)
		return result
	}
	result.Status = ChannelStatusSent
	return result
}

// channelTarget is the masked destination shown in a ChannelResult: webhook
// and IM bot URLs lose their query and fragment (the bot tokens ride there),
// an email address is shown as is.
func channelTarget(ch model.AlertChannel) string {
	if ch.Type == "email" {
		return strings.Join(ch.EmailTo, ",")
	}
	return maskChannelTarget(ch.URL)
}

// maskChannelTarget drops the query and fragment of a URL, keeping scheme,
// host and path: dingtalk bot URLs carry their access_token in the query. A
// URL with nothing to strip is returned as it came (not re-encoded).
func maskChannelTarget(raw string) string {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		// Not parseable: keep only the part before the first ? or #, which
		// cannot carry the token half of the address.
		if i := strings.IndexAny(trimmed, "?#"); i >= 0 {
			trimmed = trimmed[:i]
		}
		return trimmed
	}
	if u.RawQuery == "" && u.Fragment == "" {
		return trimmed
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// sendErrorText renders a send failure without the address: url.Error texts
// embed the full URL, and bot webhook tokens ride in its query.
func sendErrorText(what string, err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return what + " " + maskChannelTarget(ue.URL) + ": " + ue.Err.Error()
	}
	return what + ": " + err.Error()
}

// recordAlertEvent leaves the history row behind a firing. Headline numbers
// are the values at trigger time; the write is best-effort — a failed row
// must not affect the sends themselves.
func (s *BudgetAlertService) recordAlertEvent(alert model.BudgetAlert, payload AlertPayload, periodType string, results []model.ChannelResult, status string, took time.Duration) {
	if s.eventRepo == nil {
		return
	}
	channelsJSON, err := json.Marshal(results)
	if err != nil {
		slog.Warn("budget alert event channels encode failed", "alert_id", alert.ID, "error", err)
		channelsJSON = []byte("[]")
	}
	ev := &model.BudgetAlertEvent{
		AlertID:      alert.ID,
		OrgID:        alert.OrgID,
		Scope:        payload.Scope,
		TargetID:     mustParseTargetID(payload.TargetID),
		ThresholdPct: alert.ThresholdPct,
		Spent:        payload.Spent,
		Budget:       payload.Budget,
		UsagePct:     payload.UsagePct,
		PeriodType:   periodType,
		PeriodKey:    PeriodKey(periodType),
		Level:        alertLevel(payload.UsagePct),
		Channels:     datatypes.JSON(channelsJSON),
		Status:       status,
		DurationMs:   int(took.Milliseconds()),
	}
	ctx, cancel := context.WithTimeout(context.Background(), alertChannelTimeout)
	defer cancel()
	if err := s.eventRepo.CreateEvent(ctx, ev); err != nil {
		slog.Warn("budget alert event record failed", "alert_id", alert.ID, "error", err)
	}
}

// mustParseTargetID mirrors CheckAndAlert's own parse (it only dispatches
// for ids that parsed), so a failure here is a bug, not an input condition.
func mustParseTargetID(targetID string) int64 {
	id, _ := strconv.ParseInt(targetID, 10, 64)
	return id
}

func isInternalIP(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// Hostname that isn't a bare IP — resolve via DNS
		ips, err := net.LookupIP(host)
		if err != nil || len(ips) == 0 {
			return true // treat unresolvable as internal to be safe
		}
		for _, resolved := range ips {
			if isInternalIPAddr(resolved) {
				return true
			}
		}
		return false
	}
	return isInternalIPAddr(ip)
}

func isInternalIPAddr(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}
