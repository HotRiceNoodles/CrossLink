package service

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/settings"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type UsageService struct {
	repo              *repository.UsageLogRepo
	contentLogEnabled atomic.Bool
	middlewareLogCfg  atomic.Value // *MiddlewareLogConfig
	// pricing counts a written row's tokens against the pricing volume
	// tiers (nil = no volume counting).
	pricing atomic.Pointer[UsagePricingCounter]
	// durable is how a billing row that settles outside a request is handed
	// to the ledger; nil = straight to the database (SetDurableSink).
	durable atomic.Pointer[func(*UsageEntry)]
}

// UsagePricingCounter is the sink the usage pipeline reports every written
// row to; *PricingEngine implements it.
type UsagePricingCounter interface {
	Count(ctx context.Context, entry *UsageEntry)
}

// SetPricingCounter installs the volume-tier counter fed by the usage
// pipeline.
func (s *UsageService) SetPricingCounter(c UsagePricingCounter) {
	s.pricing.Store(&c)
}

// countPricingVolume runs after a row is durably written, so a row that
// stays in the WAL is not counted until it is replayed and committed.
func (s *UsageService) countPricingVolume(ctx context.Context, entry *UsageEntry) {
	if p := s.pricing.Load(); p != nil {
		(*p).Count(ctx, entry)
	}
}

type MiddlewareLogConfig struct {
	AuthFailure        bool `json:"auth_failure"`
	Forbidden          bool `json:"forbidden"`
	RateLimit          bool `json:"rate_limit"`
	BadRequest         bool `json:"bad_request"`
	BudgetExceeded     bool `json:"budget_exceeded"`
	NotFound           bool `json:"not_found"`
	ServiceUnavailable bool `json:"service_unavailable"`
	ServerError        bool `json:"server_error"`
}

func (s *UsageService) SetMiddlewareLogConfig(cfg *MiddlewareLogConfig) {
	s.middlewareLogCfg.Store(cfg)
}

func (s *UsageService) GetMiddlewareLogConfig() MiddlewareLogConfig {
	v := s.middlewareLogCfg.Load()
	if v == nil {
		return MiddlewareLogConfig{
			AuthFailure: true, Forbidden: true, RateLimit: true,
			BadRequest: true, BudgetExceeded: true, NotFound: true,
			ServiceUnavailable: true, ServerError: true,
		}
	}
	return *v.(*MiddlewareLogConfig)
}

func (s *UsageService) IsMiddlewareLogEnabled(errorType string) bool {
	v := s.middlewareLogCfg.Load()
	if v == nil {
		return true
	}
	cfg := v.(*MiddlewareLogConfig)
	switch errorType {
	case "auth_failure":
		return cfg.AuthFailure
	case "forbidden":
		return cfg.Forbidden
	case "rate_limit":
		return cfg.RateLimit
	case "bad_request":
		return cfg.BadRequest
	case "budget_exceeded":
		return cfg.BudgetExceeded
	case "not_found":
		return cfg.NotFound
	case "service_unavailable":
		return cfg.ServiceUnavailable
	default:
		return true
	}
}

func NewUsageService(repo *repository.UsageLogRepo) *UsageService {
	return &UsageService{repo: repo}
}

func (s *UsageService) SetContentLogEnabled(enabled bool) {
	s.contentLogEnabled.Store(enabled)
}

func (s *UsageService) IsContentLogEnabled() bool {
	return s.contentLogEnabled.Load()
}

type UsageEntry struct {
	// EventID is the stable idempotency key of this billing event. Minted
	// exactly once at submit time (handler.submitUsageEntryFunc) and
	// serialized into the disk spool, so a replay of an already-committed
	// row collides on the usage_logs unique index instead of double-billing.
	// Empty for legacy direct-Log callers (admin playground), which have no
	// replay path and fall back to a one-shot UUID inside buildUsageLog.
	EventID string
	// EventTime is when the event happened, written to the row's created_at.
	// It is fixed together with EventID and travels with it through the disk
	// spool: usage_logs is partitioned by month on PostgreSQL, where the
	// unique index is (event_id, created_at), so a replay is only recognised
	// as the same event if it writes the same created_at. Zero on a spool
	// line from before the time was recorded, and on a direct Log caller's
	// entry; buildUsageLog then gives the entry the current time.
	EventTime time.Time
	// GinRequestID carries the gateway request id (the SAME id the budget
	// reserve/settle markers and the request log line use). Persisted into
	// usage_logs.request_id so a row is AUDITABLY joinable to its marks,
	// ledger tasks and log lifecycle (r47 forensics 2026-10-21: the old
	// per-row uuid[:8] lived in a different id space, making per-request
	// miss/double-billing checks impossible). Empty for callers without a
	// request context (probes) — buildUsageLog falls back to the uuid.
	GinRequestID   string
	RouteType      string
	ModelRequested string
	ModelUsed      string
	ProviderID     int64
	// ProviderAccountID is the plan-pool account that served the request
	// (0 = non-pool route). Serialized into the disk spool with the entry, so
	// the field is additive: pre-existing spool lines decode it as zero.
	ProviderAccountID int64
	// PlanOverflow / PlanOverflowFromProviderID / AffinityHit: see model.UsageLog.
	PlanOverflow               bool
	PlanOverflowFromProviderID int64
	AffinityHit                bool
	APIKeyID                   int64
	TeamID                     int64
	OrgID                      int64
	// Attribution is filled by middleware.AttributeUsage, or by the submitter
	// of a task that is billed later; zero = no such owner.
	UserID        int64
	ProjectID     int64
	ApplicationID int64
	CostCenterID  int64
	InputTokens   int
	OutputTokens  int
	InputPrice    float64
	OutputPrice   float64
	LatencyMs     int64
	FirstTokenMs  int64
	StatusCode    int
	ErrorType     string
	// Error observability L1: sanitized error text + upstream status/code.
	// UpstreamStatus 0 = gateway-side rejection, not an upstream response.
	ErrorMessage      string
	UpstreamStatus    int
	UpstreamErrorCode string
	// Error observability L1.5: upstream error.type/param and the gateway
	// stage the request died at.
	UpstreamErrorType  string
	UpstreamErrorParam string
	ErrorStage         string
	// Attempts is the serialized fallback timeline; nil on clean single-attempt
	// successes (error observability L2).
	Attempts              datatypes.JSON
	UserMessage           string
	ModelResponse         string
	FallbackCount         int
	RetryCount            int
	GuardrailTriggered    bool
	GuardrailRule         string
	GuardrailTruncated    bool
	AgentType             string
	SecurityEvents        datatypes.JSON
	CacheHit              bool
	ReasoningTokens       int
	CacheReadTokens       int
	CacheCreationTokens   int
	CacheCreation1hTokens int
	// EngineCacheCreatedTokens: what the self-hosted engine's KV prefix cache
	// wrote (see model.UsageLog.EngineCacheCreatedTokens). Recorded, never priced.
	EngineCacheCreatedTokens int
	// CacheDiscount records the cache price adjustment (see
	// model.UsageLog.CacheDiscount); nil = not recorded.
	CacheDiscount *float64
	// Responses observability (方案 L1): populated by the responses handler —
	// service_tier (empty = default) and tools_used audit JSON.
	ServiceTier     string
	ToolsUsed       datatypes.JSON
	SessionID       string
	TemplateID      *int64 // prompt template that assembled this request (nil = none)
	ImageCount      int
	ImageSize       string
	ImageQuality    string
	PrecomputedCost float64
	PriceMultiplier float64 // key's price multiplier (1.0 = no markup)
	// PricingDetail records which pricing rules produced InputPrice /
	// OutputPrice (see router.RouteResult.PricingDetail); nil = list price.
	PricingDetail datatypes.JSON
	// Context quality analysis fields — nil = unanalyzed (cache-hit or analysis failure).
	SystemTokens         *int
	HistoryTokens        *int
	QuestionTokens       *int
	ToolTokens           *int
	ToolOutputTokens     *int
	ContextWindow        *int
	ContextUtilizationBp *int
	AnalysisFlags        *int
	ContextSnapshot      datatypes.JSON
	// UpstreamRequestID is the id the upstream response carried back (see
	// model.UsageLog.UpstreamRequestID); empty when there was no upstream call.
	UpstreamRequestID string
	// PromptHash / LoopDepth come from LoopFingerprint(body); zero values mean
	// the submitter computed none (see model.UsageLog).
	PromptHash string
	LoopDepth  int
	// Routing trace (migration 000141, design §2.3): the rule that shaped the
	// request and the compute zone it was pinned to. Stamped by
	// middleware.AttributeUsage from the gin context the resolver's pipeline
	// filled; zero values mean the request was free to go anywhere. Serialized
	// through the disk spool like the rest of the entry, so pre-field spool
	// lines decode as zero.
	RoutingRuleID   int64
	RoutingRuleName string
	RoutingZone     string
	// Classifier trace (migration 000144): the routing classifier that read
	// the request, and what it said (router.LabelTrace, marshalled). Stamped
	// by middleware.AttributeUsage from the gin context the engine's sink
	// filled; zero values mean the request was not classified.
	ClassifierID     int64
	ClassifierDetail datatypes.JSON
	// StreamEnd / TokensEstimated: see model.UsageLog. Serialized through the
	// disk spool like the rest of the entry, so a line written before the
	// fields existed decodes as "" / false.
	StreamEnd       string
	TokensEstimated bool
	// PricingInputs and Meters say how the cost of this entry was computed,
	// where that is more than quantity times price: the cache pricing, the
	// service tier, the builtin tool fees of a Responses request; and the
	// non-token quantities (images, speech characters, seconds, videos).
	// They feed the billing lines (BuildBillingLines) and nothing else — the
	// cost itself is already in the entry. Serialized through the disk spool
	// like the rest of the entry, so a line written before they existed
	// decodes them as absent: that row is written without its lines.
	PricingInputs *PricingInputs `json:",omitempty"`
	Meters        []Meter        `json:",omitempty"`
}

func (e *UsageEntry) cost() float64 {
	// A caller that already ran cache pricing records CacheDiscount (even when
	// the settled cost is 0, e.g. 100% cache-read discount with 0 output);
	// honor PrecomputedCost rather than falling back to list price.
	if e.PrecomputedCost > 0 || e.CacheDiscount != nil {
		if e.PrecomputedCost < 0 {
			return 0
		}
		return e.PrecomputedCost
	}
	return e.InputPrice*float64(e.InputTokens)/1000 + e.OutputPrice*float64(e.OutputTokens)/1000
}

func buildUsageLog(entry *UsageEntry) *model.UsageLog {
	mult := entry.PriceMultiplier
	if mult <= 0 {
		mult = 1.0
	}
	upstreamCost := entry.cost()
	// Stable billing-event id (F34): prefer the one minted at submit time so
	// retries/replays of the SAME entry dedupe on the unique index; only
	// direct-Log callers without a submit path mint here (one-shot, no
	// replay, same effective behavior as before).
	eventID := entry.EventID
	if eventID == "" {
		eventID = uuid.New().String()
	}
	// The row's created_at is the event's own time, so that every write of
	// this entry carries the same one (see UsageEntry.EventTime). An entry
	// that has none is given the current time, and keeps it: writing the same
	// entry again writes the same created_at.
	if entry.EventTime.IsZero() {
		entry.EventTime = time.Now().UTC()
	}
	// Strings that come from a request header, a request body or an upstream
	// answer are cut to their column on the way in (ledgerString): a value the
	// database refuses would not be stored at all.
	log := &model.UsageLog{
		RequestID:      ledgerString(firstNonEmpty(entry.GinRequestID, uuid.New().String()), usageColRequestID),
		EventID:        &eventID,
		RouteType:      ledgerString(entry.RouteType, usageColRouteType),
		ModelRequested: ledgerString(entry.ModelRequested, usageColModel),
		ModelUsed:      ledgerString(entry.ModelUsed, usageColModel),
		InputTokens:    entry.InputTokens,
		OutputTokens:   entry.OutputTokens,
		Cost:           upstreamCost,
		BillableCost:   upstreamCost * mult,
		CreatedAt:      entry.EventTime,
		// Single-currency: the row currency is the deployment-wide fixed
		// billing_currency (write-once), never a per-request choice.
		Currency:                 settings.PlatformCurrency(),
		LatencyMs:                int(entry.LatencyMs),
		StatusCode:               entry.StatusCode,
		ErrorType:                ledgerString(entry.ErrorType, usageColErrorType),
		FallbackCount:            entry.FallbackCount,
		RetryCount:               entry.RetryCount,
		GuardrailTriggered:       entry.GuardrailTriggered,
		GuardrailRule:            ledgerString(entry.GuardrailRule, usageColGuardrailRule),
		GuardrailTruncated:       entry.GuardrailTruncated,
		CacheHit:                 entry.CacheHit,
		AgentType:                ledgerString(entry.AgentType, usageColAgentType),
		SecurityEvents:           ledgerJSON(entry.SecurityEvents),
		ReasoningTokens:          entry.ReasoningTokens,
		CacheReadTokens:          entry.CacheReadTokens,
		CacheCreationTokens:      entry.CacheCreationTokens,
		CacheCreation1hTokens:    entry.CacheCreation1hTokens,
		EngineCacheCreatedTokens: entry.EngineCacheCreatedTokens,
		CacheDiscount:            entry.CacheDiscount,
		ServiceTier:              ledgerString(entry.ServiceTier, usageColServiceTier),
		ToolsUsed:                ledgerJSON(entry.ToolsUsed),
		StreamEnd:                ledgerString(entry.StreamEnd, usageColStreamEnd),
		TokensEstimated:          entry.TokensEstimated,
		SessionID:                ledgerString(entry.SessionID, usageColSessionID),
		PlanOverflow:             entry.PlanOverflow,
		AffinityHit:              entry.AffinityHit,
	}
	if entry.FirstTokenMs > 0 {
		ms := int(entry.FirstTokenMs)
		log.FirstTokenMs = &ms
	}
	if entry.ProviderID > 0 {
		log.ProviderID = &entry.ProviderID
	}
	if entry.ProviderAccountID > 0 {
		id := entry.ProviderAccountID
		log.ProviderAccountID = &id
	}
	if entry.PlanOverflowFromProviderID > 0 {
		id := entry.PlanOverflowFromProviderID
		log.PlanOverflowFromProviderID = &id
	}
	if entry.APIKeyID > 0 {
		log.APIKeyID = &entry.APIKeyID
	}
	if entry.TeamID > 0 {
		log.TeamID = &entry.TeamID
	}
	if entry.OrgID > 0 {
		log.OrgID = &entry.OrgID
	}
	log.UserID = attributionID(entry.UserID)
	log.ProjectID = attributionID(entry.ProjectID)
	log.ApplicationID = attributionID(entry.ApplicationID)
	log.CostCenterID = attributionID(entry.CostCenterID)
	if entry.TemplateID != nil {
		log.TemplateID = entry.TemplateID
	}
	if v := ledgerText(entry.UserMessage); v != "" {
		log.UserMessage = &v
	}
	if v := ledgerText(entry.ModelResponse); v != "" {
		log.ModelResponse = &v
	}
	if v := ledgerText(entry.ErrorMessage); v != "" {
		log.ErrorMessage = &v
	}
	if entry.UpstreamStatus > 0 {
		us := entry.UpstreamStatus
		log.UpstreamStatus = &us
	}
	if v := ledgerString(entry.UpstreamErrorCode, usageColUpstreamError); v != "" {
		log.UpstreamErrorCode = &v
	}
	if v := ledgerString(entry.UpstreamErrorType, usageColUpstreamError); v != "" {
		log.UpstreamErrorType = &v
	}
	if v := ledgerString(entry.UpstreamErrorParam, usageColUpstreamParam); v != "" {
		log.UpstreamErrorParam = &v
	}
	if v := ledgerString(entry.ErrorStage, usageColErrorStage); v != "" {
		log.ErrorStage = &v
	}
	if len(entry.Attempts) > 0 {
		log.Attempts = ledgerJSON(entry.Attempts)
	}
	if entry.ImageCount > 0 {
		cnt := int64(entry.ImageCount)
		log.ImageCount = &cnt
	}
	if v := ledgerString(entry.ImageSize, usageColImageAttribute); v != "" {
		log.ImageSize = &v
	}
	if v := ledgerString(entry.ImageQuality, usageColImageAttribute); v != "" {
		log.ImageQuality = &v
	}
	log.SystemTokens = entry.SystemTokens
	log.HistoryTokens = entry.HistoryTokens
	log.QuestionTokens = entry.QuestionTokens
	log.ToolTokens = entry.ToolTokens
	log.ToolOutputTokens = entry.ToolOutputTokens
	log.ContextWindow = entry.ContextWindow
	log.ContextUtilizationBp = entry.ContextUtilizationBp
	log.AnalysisFlags = entry.AnalysisFlags
	log.ContextSnapshot = ledgerJSON(entry.ContextSnapshot)
	if len(entry.PricingDetail) > 0 {
		log.PricingDetail = ledgerJSON(entry.PricingDetail)
	}
	log.UpstreamRequestID = ledgerString(entry.UpstreamRequestID, usageColUpstreamRequestID)
	log.PromptHash = entry.PromptHash
	log.LoopDepth = entry.LoopDepth
	log.RoutingRuleID = entry.RoutingRuleID
	log.RoutingRuleName = ledgerString(entry.RoutingRuleName, usageColRoutingRuleName)
	log.RoutingZone = ledgerString(entry.RoutingZone, usageColRoutingZone)
	log.ClassifierID = entry.ClassifierID
	if entry.ClassifierID != 0 && carriesJSON(entry.ClassifierDetail) {
		log.ClassifierDetail = ledgerJSON(entry.ClassifierDetail)
	}
	return log
}

// carriesJSON reports whether a nullable JSON column's value is a document.
// An absent value comes back two ways — empty on the direct path, the
// literal null after the entry's round trip through the disk spool — and
// both must read as "nothing recorded", never be written as a JSON null.
func carriesJSON(raw datatypes.JSON) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// SetDurableSink installs the path a billing row that settles outside a
// request takes to the ledger. Every request handler submits its row through
// a durable path — write-ahead log first, bounded workers, a bounded write,
// the emergency spool — so a database that is down for a moment costs no
// row. Work that settles on its own schedule (a finished video task, an
// executed batch file) has no request to submit from and wrote straight to
// the database: the row was lost for good when that one write failed, while
// the supplier's bill and the budget's charge stood. The app installs the
// handlers' path at startup; with none installed Submit writes as before.
func (s *UsageService) SetDurableSink(sink func(*UsageEntry)) { s.durable.Store(&sink) }

// Submit writes one billing row that settles outside a request — through the
// durable sink when one is installed, straight to the database otherwise.
func (s *UsageService) Submit(entry *UsageEntry) {
	if sink := s.durable.Load(); sink != nil {
		(*sink)(entry)
		return
	}
	s.Log(context.Background(), entry)
}

func (s *UsageService) Log(ctx context.Context, entry *UsageEntry) {
	log := buildUsageLog(entry)
	if err := s.create(ctx, log, entry); err != nil {
		slog.Error("failed to write usage log", "error", err)
		return
	}
	s.countPricingVolume(ctx, entry)
}

// LogChecked is Log with the DB result surfaced: nil means the row is
// durably stored. The usage spill replay relies on this ack — a row leaves
// the spool only when this returns nil.
func (s *UsageService) LogChecked(ctx context.Context, entry *UsageEntry) error {
	kept, err := s.withoutStored(ctx, []*UsageEntry{entry})
	if err != nil {
		slog.Error("could not check whether the usage event is already stored", "error", err)
		return err
	}
	if len(kept) == 0 {
		return nil
	}
	log := buildUsageLog(kept[0])
	if err := s.create(ctx, log, kept[0]); err != nil {
		slog.Error("failed to write usage log", "error", err)
		return err
	}
	s.countPricingVolume(ctx, kept[0])
	return nil
}

// LogBatchChecked is LogChecked for rows written together — a WAL replay
// round, or live rows that piled up behind a busy usage pool: one
// multi-values INSERT (one commit/fsync) instead of one transaction per row.
// nil means EVERY row in entries is durably present — conflict-noop rows
// count as present (EventID unique index), which is exactly the spool's ack
// semantics. A non-nil error means the whole batch must stay in the WAL.
func (s *UsageService) LogBatchChecked(ctx context.Context, entries []*UsageEntry) error {
	if len(entries) == 0 {
		return nil
	}
	entries, err := s.withoutStored(ctx, entries)
	if err != nil {
		slog.Error("could not check whether replayed usage events are already stored", "error", err)
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	logs := make([]*model.UsageLog, len(entries))
	for i, e := range entries {
		logs[i] = buildUsageLog(e)
	}
	if err := s.createBatch(ctx, logs, entries); err != nil {
		slog.Error("failed to write usage log batch", "rows", len(logs), "error", err)
		return err
	}
	for _, e := range entries {
		s.countPricingVolume(ctx, e)
	}
	return nil
}

// withoutStored drops the entries an insert could not recognise as already
// stored: an event with an id but no time of its own — a spool line from
// before the time was recorded — would be written with a new created_at, and
// on a partitioned usage_logs, whose unique index is (event_id, created_at),
// that would be a second row of the same event. For those the table is asked
// whether the row is there. Entries with a time of their own are left to the
// index.
//
// An error means it is not known: the caller keeps the rows in the WAL for
// the next round rather than risk writing one twice.
func (s *UsageService) withoutStored(ctx context.Context, entries []*UsageEntry) ([]*UsageEntry, error) {
	var ids []string
	for _, e := range entries {
		if e.EventID != "" && e.EventTime.IsZero() {
			ids = append(ids, e.EventID)
		}
	}
	if len(ids) == 0 {
		return entries, nil
	}
	stored, err := s.repo.StoredEventIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	kept := make([]*UsageEntry, 0, len(entries))
	for _, e := range entries {
		if e.EventID != "" && e.EventTime.IsZero() && stored[e.EventID] {
			continue
		}
		kept = append(kept, e)
	}
	return kept, nil
}

// firstNonEmpty returns the first argument that is non-empty.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
