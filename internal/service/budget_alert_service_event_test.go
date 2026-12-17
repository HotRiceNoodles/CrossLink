package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func int64Ptr(v int64) *int64 { return &v }

// payloadFloat reads a number out of the decoded webhook body without
// assuming the key made it (a failed decode must assert, not panic).
func payloadFloat(t *testing.T, body map[string]any, key string) float64 {
	t.Helper()
	v, ok := body[key].(float64)
	require.True(t, ok, "payload key %s is a number: %v", key, body[key])
	return v
}

// The budget alert pipeline: channel resolution, the replaceable sender, the
// event row a firing leaves behind, and MarkTriggered's only-when-delivered
// rule. The webhook client is swapped for a plain one so an httptest server
// (loopback) can receive the sends the SSRF-safe default would refuse.

type budgetAlertEnv struct {
	db        *gorm.DB
	svc       *BudgetAlertService
	alertRepo *repository.BudgetAlertRepo
	eventRepo *repository.BudgetAlertEventRepo
}

func newBudgetAlertEnv(t *testing.T) *budgetAlertEnv {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.BudgetAlert{}, &model.BudgetAlertEvent{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	alertRepo := repository.NewBudgetAlertRepo(db)
	eventRepo := repository.NewBudgetAlertEventRepo(db)
	svc := NewBudgetAlertService(alertRepo, eventRepo)
	// The default client refuses loopback by policy; tests hand the sends a
	// plain client and point it at an httptest server.
	svc.client = &http.Client{Timeout: 2 * time.Second}
	return &budgetAlertEnv{db: db, svc: svc, alertRepo: alertRepo, eventRepo: eventRepo}
}

func (e *budgetAlertEnv) seedAlert(t *testing.T, alert *model.BudgetAlert) *model.BudgetAlert {
	t.Helper()
	require.NoError(t, e.alertRepo.Create(context.Background(), alert))
	return alert
}

func (e *budgetAlertEnv) events(t *testing.T) []model.BudgetAlertEvent {
	t.Helper()
	var events []model.BudgetAlertEvent
	require.NoError(t, e.db.Order("id ASC").Find(&events).Error)
	return events
}

func (e *budgetAlertEnv) alertByID(t *testing.T, id int64) *model.BudgetAlert {
	t.Helper()
	alert, err := e.alertRepo.GetByID(context.Background(), id)
	require.NoError(t, err)
	return alert
}

func channelsJSON(t *testing.T, channels ...model.AlertChannel) datatypes.JSON {
	t.Helper()
	raw, err := json.Marshal(channels)
	require.NoError(t, err)
	return datatypes.JSON(raw)
}

// A legacy single-webhook rule (empty channels + webhook_url) fires through
// the default sender and leaves one sent event whose target is masked.
func TestBudgetAlertService_LegacyWebhookFiresAndRecordsSent(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	var hits int32
	seenBody := map[string]any{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		mu.Unlock()
		w.WriteHeader(200)
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()

	alert := env.seedAlert(t, &model.BudgetAlert{
		TeamID: int64Ptr(7), OrgID: int64Ptr(2), ThresholdPct: 80, WebhookURL: srv.URL + "?access_token=secret-token",
	})

	env.svc.dispatchAlert(*alert, "team", alert.ID, "monthly", fmt.Sprintf("%d", alert.ID), 90, 100, 90)

	assert.EqualValues(t, 1, atomic.LoadInt32(&hits), "the legacy webhook got the payload")
	mu.Lock()
	defer mu.Unlock()
	assert.InDelta(t, 90, payloadFloat(t, seenBody, "usage_pct"), 0.001)
	assert.InDelta(t, float64(alert.ID), payloadFloat(t, seenBody, "alert_id"), 0.001)
	assert.InDelta(t, 80, payloadFloat(t, seenBody, "threshold"), 0.001)
	assert.Equal(t, "team", seenBody["scope"])
	assert.Contains(t, seenBody, "triggered_at")
	assert.Contains(t, seenBody, "suggested_action")
	assert.Contains(t, seenBody, "action_type")
	assert.Contains(t, seenBody, "spent")
	assert.Contains(t, seenBody, "budget")
	assert.Contains(t, seenBody, "target_id")

	events := env.events(t)
	require.Len(t, events, 1, "one firing, one event row")
	ev := events[0]
	assert.Equal(t, ChannelStatusSent, ev.Status)
	assert.Equal(t, AlertLevelBudgetCritical, ev.Level, "usage 90% is critical")
	assert.Equal(t, "team", ev.Scope)
	assert.Equal(t, alert.ID, ev.TargetID)
	assert.Equal(t, "monthly", ev.PeriodType)
	assert.Equal(t, PeriodKey("monthly"), ev.PeriodKey)
	assert.InDelta(t, 90, ev.UsagePct, 0.001)
	assert.InDelta(t, 100, ev.Budget, 0.001)
	assert.InDelta(t, 90, ev.Spent, 0.001)
	assert.EqualValues(t, 80, ev.ThresholdPct)
	require.NotNil(t, ev.OrgID, "the event carries the alert's organization")
	assert.Equal(t, *alert.OrgID, *ev.OrgID)

	var results []model.ChannelResult
	require.NoError(t, json.Unmarshal(ev.Channels, &results))
	require.Len(t, results, 1)
	assert.Equal(t, "webhook", results[0].Type)
	assert.Equal(t, ChannelStatusSent, results[0].Status)
	assert.NotContains(t, results[0].Target, "secret-token", "the query string is masked away")
	assert.True(t, strings.HasPrefix(srv.URL, results[0].Target), "target keeps scheme and host: %s", results[0].Target)
	assert.NotContains(t, results[0].Target, "?", "no query in the target")

	reloaded := env.alertByID(t, alert.ID)
	require.NotNil(t, reloaded.LastTriggeredAt, "MarkTriggered ran: a channel was delivered")
}

// Two channels, one up one down: the event reads partial and MarkTriggered
// still runs — the alert went out somewhere.
func TestBudgetAlertService_PartialSendMarksTriggered(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	var up, down int32
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&up, 1); w.WriteHeader(200) }))
	defer ok.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&down, 1); w.WriteHeader(500) }))
	defer broken.Close()

	alert := env.seedAlert(t, &model.BudgetAlert{
		KeyID: int64Ptr(9), ThresholdPct: 50,
		Channels: channelsJSON(t,
			model.AlertChannel{Type: "webhook", URL: ok.URL},
			model.AlertChannel{Type: "webhook", URL: broken.URL},
		),
	})

	env.svc.dispatchAlert(*alert, "key", alert.ID, "daily", "9", 60, 100, 60)

	assert.EqualValues(t, 1, atomic.LoadInt32(&up))
	assert.EqualValues(t, 1, atomic.LoadInt32(&down))
	events := env.events(t)
	require.Len(t, events, 1)
	assert.Equal(t, ChannelStatusPartial, events[0].Status)
	assert.Equal(t, AlertLevelThreshold, events[0].Level, "60% under 80% is the rule's own level")
	// duration_ms is the whole dispatch in whole milliseconds; two loopback
	// posts can legitimately land inside one millisecond, so only the field
	// being present (zero or more) is asserted implicitly by the schema.

	var results []model.ChannelResult
	require.NoError(t, json.Unmarshal(events[0].Channels, &results))
	require.Len(t, results, 2)
	assert.Equal(t, ChannelStatusSent, results[0].Status)
	assert.Equal(t, ChannelStatusFailed, results[1].Status)
	assert.NotEmpty(t, results[1].Error, "the failure carries a reason")

	reloaded := env.alertByID(t, alert.ID)
	require.NotNil(t, reloaded.LastTriggeredAt)
}

// All channels down: the event reads failed and the alert stays unmarked, so
// the next request fires again.
func TestBudgetAlertService_AllFailedDoesNotMark(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	var hits int32
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&hits, 1); w.WriteHeader(503) }))
	defer broken.Close()

	alert := env.seedAlert(t, &model.BudgetAlert{
		ProjectID: int64Ptr(11), ThresholdPct: 90,
		Channels: channelsJSON(t, model.AlertChannel{Type: "webhook", URL: broken.URL}),
	})

	env.svc.dispatchAlert(*alert, "project", alert.ID, "monthly", "11", 95, 100, 95)

	assert.EqualValues(t, 1, atomic.LoadInt32(&hits))
	events := env.events(t)
	require.Len(t, events, 1)
	assert.Equal(t, ChannelStatusFailed, events[0].Status)
	assert.Equal(t, AlertLevelBudgetCritical, events[0].Level, "95% is critical, exhausted starts at 100")
	reloaded := env.alertByID(t, alert.ID)
	assert.Nil(t, reloaded.LastTriggeredAt, "nothing delivered: no mark, so the next request retries")
}

// No channels at all (neither the array nor the legacy URL): nothing is sent
// and nothing is recorded.
func TestBudgetAlertService_NoChannelsSendsNothing(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	alert := env.seedAlert(t, &model.BudgetAlert{TeamID: int64Ptr(3), ThresholdPct: 80})

	env.svc.dispatchAlert(*alert, "team", alert.ID, "monthly", "3", 99, 100, 99)

	assert.Empty(t, env.events(t), "no channel, no event")
	reloaded := env.alertByID(t, alert.ID)
	assert.Nil(t, reloaded.LastTriggeredAt)
}

// The community default sender only speaks webhook; mail and IM report
// unsupported rather than silently dropping.
func TestBudgetAlertService_DefaultSenderUnsupportedChannels(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	alert := model.BudgetAlert{ID: 5, ThresholdPct: 80}
	payload := buildAlertPayload(alert, "team", "3", "monthly", 85, 100, 85)
	results := env.svc.defaultAlertSender(context.Background(), alert, payload, []model.AlertChannel{
		{Type: "email", EmailTo: []string{"ops@example.com"}},
		{Type: "im", URL: "https://open.feishu.cn/open-apis/bot/v2/hook/tok", IMType: "feishu"},
		{Type: "sms"},
	})
	require.Len(t, results, 3)
	for i, want := range []string{"email", "im", "sms"} {
		assert.Equal(t, want, results[i].Type)
		assert.Equal(t, ChannelStatusFailed, results[i].Status)
		assert.Equal(t, "unsupported channel", results[i].Error)
	}
	assert.Equal(t, "ops@example.com", results[0].Target, "an email address is shown as is")
	assert.Equal(t, "https://open.feishu.cn/open-apis/bot/v2/hook/tok", results[1].Target)
}

// The default webhook sender reports failures with the token part of the
// address masked — url.Error texts embed the full URL.
func TestBudgetAlertService_DefaultSenderWebhookFailureMasksTarget(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	alert := model.BudgetAlert{ID: 6, ThresholdPct: 80}
	payload := buildAlertPayload(alert, "team", "3", "monthly", 85, 100, 85)

	// A server that answers, then closes: the request fails with a
	// connection error that names the URL.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	results := env.svc.defaultAlertSender(context.Background(), alert, payload,
		[]model.AlertChannel{{Type: "webhook", URL: srv.URL + "/hook?access_token=topsecret"}})
	require.Len(t, results, 1)
	assert.Equal(t, ChannelStatusFailed, results[0].Status)
	assert.NotContains(t, results[0].Target, "topsecret")
	assert.NotContains(t, results[0].Error, "topsecret", "the error text is masked too")
}

// The four levels, and the payload shape the senders receive.
func TestBudgetAlertService_Levels(t *testing.T) {
	t.Parallel()
	cases := map[float64]string{
		100:   AlertLevelBudgetExhausted,
		150:   AlertLevelBudgetExhausted,
		99.9:  AlertLevelBudgetCritical,
		90:    AlertLevelBudgetCritical,
		89.9:  AlertLevelBudgetWarning,
		80:    AlertLevelBudgetWarning,
		79.9:  AlertLevelThreshold,
		50.55: AlertLevelThreshold,
	}
	for pct, want := range cases {
		assert.Equal(t, want, alertLevel(pct), "pct %.2f", pct)
	}

	alert := model.BudgetAlert{ID: 8, ThresholdPct: 70, OrgID: int64Ptr(4)}
	p := buildAlertPayload(alert, "org", "4", "weekly", 55, 100, 55)
	assert.Equal(t, "org", p.Scope)
	assert.Equal(t, "4", p.TargetID)
	assert.Equal(t, "weekly", p.Period)
	assert.Equal(t, int16(70), p.Threshold)
	assert.EqualValues(t, 8, p.AlertID)
	require.NotNil(t, p.OrgID)
	assert.Equal(t, int64(4), *p.OrgID)
	assert.NotEmpty(t, p.TriggeredAt)

	// Platform-created alert: org_id rides as null in the JSON.
	plain := buildAlertPayload(model.BudgetAlert{ID: 9}, "key", "1", "monthly", 1, 2, 50)
	raw, err := json.Marshal(plain)
	require.NoError(t, err)
	var shaped map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &shaped))
	for _, key := range []string{"scope", "target_id", "spent", "budget", "usage_pct", "threshold", "triggered_at", "suggested_action", "action_type", "alert_id", "org_id"} {
		assert.Contains(t, shaped, key, "payload key %s is part of the frozen shape", key)
	}
	assert.Len(t, shaped, 11, "exactly the frozen shape: nine original keys plus alert_id and org_id")
	assert.Nil(t, plain.OrgID)
	assert.Equal(t, "null", string(shaped["org_id"]))
	assert.NotContains(t, shaped, "period", "period stays out of the webhook JSON")
}

// CheckAndAlert end to end: threshold met, one firing, one event, mark set.
func TestBudgetAlertService_CheckAndAlertEndToEnd(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	alert := env.seedAlert(t, &model.BudgetAlert{
		TeamID: int64Ptr(21), ThresholdPct: 80, WebhookURL: srv.URL,
	})

	env.svc.CheckAndAlert(context.Background(), "team", "21", "monthly", 85, 100)

	// The mark must have landed before the second call: the event row is
	// written just before MarkTriggered, so waiting on the row alone could
	// race the dedup check.
	require.Eventually(t, func() bool {
		if len(env.events(t)) != 1 {
			return false
		}
		return env.alertByID(t, alert.ID).LastTriggeredAt != nil
	}, 3*time.Second, 20*time.Millisecond, "the firing leaves one event row and a mark")

	// A second call in the same period is a no-op: already triggered.
	env.svc.CheckAndAlert(context.Background(), "team", "21", "monthly", 95, 100)
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, env.events(t), 1, "one firing per period per threshold")
}

// A custom sender replaces the default: the results it returns drive the
// event's status and the mark.
func TestBudgetAlertService_CustomSenderDrivesStatus(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	alert := env.seedAlert(t, &model.BudgetAlert{
		KeyID:        int64Ptr(31),
		ThresholdPct: 50,
		Channels: channelsJSON(t,
			model.AlertChannel{Type: "email", EmailTo: []string{"ops@example.com"}},
			model.AlertChannel{Type: "webhook", URL: "https://example.invalid/hook"},
		),
	})
	var gotPayload AlertPayload
	var gotChannels []model.AlertChannel
	env.svc.SetAlertSender(func(ctx context.Context, a model.BudgetAlert, payload AlertPayload, channels []model.AlertChannel) []model.ChannelResult {
		gotPayload = payload
		gotChannels = channels
		return []model.ChannelResult{
			{Type: "email", Target: "ops@example.com", Status: ChannelStatusSent},
			{Type: "webhook", Target: "https://example.invalid/hook", Status: ChannelStatusFailed, Error: "down"},
		}
	})

	env.svc.dispatchAlert(*alert, "key", alert.ID, "monthly", "31", 70, 100, 70)

	assert.Equal(t, "email", gotChannels[0].Type, "the sender gets the resolved channels")
	assert.Equal(t, "key", gotPayload.Scope)
	assert.EqualValues(t, alert.ID, gotPayload.AlertID)
	assert.Equal(t, "monthly", gotPayload.Period)
	assert.Equal(t, ChannelStatusPartial, env.events(t)[0].Status)
	reloaded := env.alertByID(t, alert.ID)
	require.NotNil(t, reloaded.LastTriggeredAt)
}

// Masking: query and fragment drop, everything else stays readable.
func TestBudgetAlertService_MaskChannelTarget(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "https://oapi.dingtalk.com/robot/send", maskChannelTarget("https://oapi.dingtalk.com/robot/send?access_token=abc123"))
	assert.Equal(t, "https://open.feishu.cn/open-apis/bot/v2/hook/xyz", maskChannelTarget("https://open.feishu.cn/open-apis/bot/v2/hook/xyz#frag"))
	assert.Equal(t, "http://10.0.0.5:8080/hook", maskChannelTarget("http://10.0.0.5:8080/hook"))
	assert.Equal(t, "https://example.com/hook", maskChannelTarget("  https://example.com/hook  "))
	assert.Equal(t, "not a url", maskChannelTarget("not a url"))
	assert.Equal(t, "https://example.com/hook", maskChannelTarget("https://example.com/hook?token=a#b"))
}

// The events repository: filters, paging and the last-event-per-alert map.
func TestBudgetAlertEventRepo_ListFilterAndLastEvents(t *testing.T) {
	t.Parallel()
	env := newBudgetAlertEnv(t)
	ctx := context.Background()
	orgA, orgB := int64(2), int64(3)
	base := time.Now().UTC().Add(-time.Hour)
	seed := func(alertID int64, orgID *int64, scope string, target int64, level, status string, at time.Time) {
		require.NoError(t, env.eventRepo.CreateEvent(ctx, &model.BudgetAlertEvent{
			AlertID: alertID, OrgID: orgID, Scope: scope, TargetID: target,
			ThresholdPct: 80, Spent: 1, Budget: 2, UsagePct: 50,
			PeriodType: "monthly", PeriodKey: "2026-12",
			Level: level, Channels: channelsJSON(t), Status: status,
			DurationMs: 12, CreatedAt: at,
		}))
	}
	seed(1, &orgA, "team", 7, AlertLevelBudgetWarning, ChannelStatusSent, base)
	seed(1, &orgA, "team", 7, AlertLevelBudgetCritical, ChannelStatusPartial, base.Add(time.Minute))
	seed(2, &orgA, "key", 9, AlertLevelBudgetWarning, ChannelStatusFailed, base.Add(2*time.Minute))
	seed(3, &orgB, "team", 7, AlertLevelBudgetWarning, ChannelStatusSent, base.Add(3*time.Minute))
	seed(4, nil, "org", 5, AlertLevelBudgetWarning, ChannelStatusSent, base.Add(4*time.Minute))

	// Filter by level and status.
	events, total, err := env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{
		OrgAll: true, Level: AlertLevelBudgetCritical, Status: ChannelStatusPartial,
	})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, events, 1)
	assert.EqualValues(t, 1, events[0].AlertID)

	// Filter by scope and target: both of alert 1's firings and alert 3's.
	_, total, err = env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{
		OrgAll: true, Scope: "team", TargetID: 7,
	})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)

	// Organization scoping: pinned, all, and none.
	_, total, err = env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{OrgID: orgA})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total, "org A: alerts 1, 2 and their events")
	_, total, err = env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{OrgAll: true})
	require.NoError(t, err)
	assert.EqualValues(t, 5, total)
	_, total, err = env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total, "the no-organization rows only")

	// Time window.
	from := base.Add(90 * time.Second)
	to := base.Add(210 * time.Second)
	_, total, err = env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{OrgAll: true, From: &from, To: &to})
	require.NoError(t, err)
	assert.EqualValues(t, 2, total, "the +2min and +3min rows")

	// Newest first, paged.
	events, total, err = env.eventRepo.ListEvents(ctx, repository.BudgetAlertEventFilter{OrgAll: true, Page: 1, PageSize: 2})
	require.NoError(t, err)
	assert.EqualValues(t, 5, total)
	require.Len(t, events, 2)
	assert.EqualValues(t, 4, events[0].AlertID, "newest first")
	assert.EqualValues(t, 3, events[1].AlertID)

	// Last event per alert: the newest of each.
	last, err := env.eventRepo.LastEventsByAlert(ctx, []int64{1, 2, 3, 4, 99})
	require.NoError(t, err)
	require.Len(t, last, 4, "99 has no events")
	assert.Equal(t, ChannelStatusPartial, last[1].Status, "alert 1's newest row")
	assert.Equal(t, ChannelStatusFailed, last[2].Status)
	assert.Equal(t, AlertLevelBudgetWarning, last[3].Level)
	assert.EqualValues(t, 4, last[4].AlertID)
	assert.Equal(t, ChannelStatusSent, last[4].Status)

	empty, err := env.eventRepo.LastEventsByAlert(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}
