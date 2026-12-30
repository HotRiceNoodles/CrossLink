package model

import (
	"time"

	"gorm.io/datatypes"
)

type UsageLog struct {
	ID        int64  `gorm:"primaryKey" json:"id"`
	RequestID string `gorm:"size:64;not null;index" json:"request_id"`
	// EventID is one half of the idempotency key of the billing event: minted
	// once per UsageEntry at submit time and carried through the disk spool,
	// so a replay of an already-committed row collides on the unique index
	// and is ignored instead of double-billing (the ONLY accounting side
	// effect of Log() is this row — budget numbers are derived from
	// usage_logs). NULL for legacy rows written before the column existed;
	// new rows always set it.
	//
	// The other half is CreatedAt. On PostgreSQL usage_logs is partitioned by
	// month (internal/usagepart), and a partitioned table's unique index has
	// to carry the partition key: there the key is (event_id, created_at),
	// which is why an event's time is fixed when the event is minted
	// (UsageEntry.EventTime). A usage_logs that is still a plain table keeps
	// the unique index on event_id alone, which is stricter and serves as
	// well. Any unique index added to usage_logs has to include created_at.
	EventID    *string `gorm:"size:36;uniqueIndex:idx_usage_logs_event_id_created_at,priority:1" json:"event_id,omitempty"`
	APIKeyID   *int64  `gorm:"index" json:"api_key_id"`
	ProviderID *int64  `gorm:"index" json:"provider_id"`
	// ProviderAccountID is the plan-pool account that served the request
	// (docs/design/coding-token-plan-pool.md): NULL for a non-pool provider
	// route and for rows written before the column existed.
	ProviderAccountID *int64  `gorm:"index" json:"provider_account_id,omitempty"`
	RouteType         string  `gorm:"size:16;not null" json:"route_type"`
	ModelRequested    string  `gorm:"size:128;not null;index" json:"model_requested"`
	ModelUsed         string  `gorm:"size:128;not null" json:"model_used"`
	InputTokens       int     `gorm:"not null;default:0" json:"input_tokens"`
	OutputTokens      int     `gorm:"not null;default:0" json:"output_tokens"`
	Cost              float64 `gorm:"type:decimal(16,8);not null;default:0" json:"cost"`
	BillableCost      float64 `gorm:"type:decimal(16,8);not null;default:0" json:"billable_cost"` // upstream cost × key price_multiplier
	LatencyMs         int     `gorm:"not null;default:0" json:"latency_ms"`
	FirstTokenMs      *int    `json:"first_token_ms"`
	StatusCode        int     `gorm:"not null" json:"status_code"`
	ErrorType         string  `gorm:"size:64" json:"error_type"`
	// Error observability (docs/plans/2026-10-07-error-observability-design.md L1).
	// ErrorMessage is the sanitized error text (truncated + org-ID redacted);
	// UpstreamStatus NULL distinguishes gateway-side rejections from upstream
	// rejections; UpstreamErrorCode is the upstream error.code when present.
	ErrorMessage      *string `gorm:"type:text" json:"error_message,omitempty"`
	UpstreamStatus    *int    `gorm:"default:null" json:"upstream_status,omitempty"`
	UpstreamErrorCode *string `gorm:"size:64" json:"upstream_error_code,omitempty"`
	// Error observability L1.5: upstream error.type/param plus the gateway
	// stage the request died at (request | admission | guardrail | resolve |
	// translate | upstream | internal) — answers "which field was rejected"
	// and "which stage failed".
	UpstreamErrorType  *string `gorm:"size:64" json:"upstream_error_type,omitempty"`
	UpstreamErrorParam *string `gorm:"size:128" json:"upstream_error_param,omitempty"`
	ErrorStage         *string `gorm:"size:16" json:"error_stage,omitempty"`
	// Attempts is the fallback timeline [{provider, model, error_type,
	// upstream_status, latency_ms, success, persistent}]; NULL when the first
	// attempt succeeded cleanly (error observability L2).
	Attempts datatypes.JSON `gorm:"default:null" json:"attempts,omitempty"`
	// Currency is row-level lineage only (single-currency design): it always
	// equals the deployment's write-once billing_currency, written explicitly
	// by the usage pipeline so exported rows stay self-describing.
	Currency      string  `gorm:"size:3;not null;default:'CNY'" json:"currency"`
	TeamID        *int64  `gorm:"index" json:"team_id"`
	UserMessage   *string `gorm:"type:text" json:"user_message,omitempty"`
	ModelResponse *string `gorm:"type:text" json:"model_response,omitempty"`
	FallbackCount int     `gorm:"not null;default:0" json:"fallback_count"`
	RetryCount    int     `gorm:"not null;default:0" json:"retry_count"`
	// Plan-pool observability (docs/design/coding-token-plan-pool.md):
	// PlanOverflow marks a request that started in a plan pool and was served
	// by a pay-as-you-go fallback (the pool was exhausted); AffinityHit marks a
	// request routed to its sticky account (KV-cache account affinity).
	PlanOverflow bool `gorm:"not null;default:false" json:"plan_overflow"`
	// PlanOverflowFromProviderID records the originating plan-pool provider when
	// PlanOverflow is true, so multi-pool models attribute overflow accurately
	// without double-counting across every pool that maps the model.
	PlanOverflowFromProviderID *int64 `gorm:"column:plan_overflow_from_provider_id" json:"plan_overflow_from_provider_id,omitempty"`
	AffinityHit                bool   `gorm:"not null;default:false" json:"affinity_hit"`
	GuardrailTriggered         bool   `gorm:"not null;default:false" json:"guardrail_triggered"`
	GuardrailRule              string `gorm:"size:255" json:"guardrail_rule,omitempty"`
	// GuardrailTruncated marks partial-coverage checks: content exceeded the
	// 500K-rune inspection limit and only its prefix was inspected.
	GuardrailTruncated bool           `gorm:"not null;default:false" json:"guardrail_truncated"`
	CacheHit           bool           `gorm:"not null;default:false" json:"cache_hit"`
	AgentType          string         `gorm:"size:32" json:"agent_type,omitempty"`
	SecurityEvents     datatypes.JSON `gorm:"default:'[]'" json:"security_events,omitempty"`
	OrgID              *int64         `gorm:"index" json:"org_id"`
	ReasoningTokens    int            `gorm:"default:0" json:"reasoning_tokens"`
	CacheReadTokens    int            `gorm:"default:0" json:"cache_read_tokens"`
	// CacheCreationTokens: Anthropic prompt-cache WRITE tokens (billed at
	// 1.25× input price; folded into InputTokens for cost, split out here for
	// observability).
	CacheCreationTokens int `gorm:"default:0" json:"cache_creation_tokens"`
	// CacheCreation1hTokens is the subset of CacheCreationTokens written with
	// Anthropic's 1-hour TTL (ephemeral_1h_input_tokens, billed at 2× input
	// price by default); stored separately so post-hoc billing audits can
	// distinguish 5m vs 1h writes.
	CacheCreation1hTokens int `gorm:"column:cache_creation_1h_tokens;default:0" json:"cache_creation_1h_tokens"`
	// EngineCacheCreatedTokens is what a self-hosted engine's KV prefix cache
	// WROTE for the request (vLLM usage.prompt_tokens_details.created_cache_tokens).
	// Observability only, beside the cache READ count CacheReadTokens: it is not
	// the Anthropic prompt-cache write CacheCreationTokens stands for, it takes
	// no price, and it is not part of InputTokens. 0 for upstreams that do not
	// report it and for rows written before the column existed.
	EngineCacheCreatedTokens int `gorm:"default:0" json:"engine_cache_created_tokens"`
	// CacheDiscount is the cache price adjustment of this request on the cost
	// basis: list-price cost − Cost. Positive = the cache saved money, negative =
	// cache writes cost more than the reads saved. Two producers, told apart by
	// CacheHit: prompt-cache read/write pricing on rows that reached an
	// upstream, the mapping's HIT multiplier on response-cache HIT rows. NULL =
	// not recorded (rows written before the column, and requests priced without
	// a cache rule such as images/video) — never read as 0.
	CacheDiscount *float64 `gorm:"type:decimal(16,8)" json:"cache_discount"`
	// Responses observability (方案 L1): effective service tier on /v1/responses
	// passthrough (empty = default / non-responses request) and the tool audit
	// object {"requested":[],"executed":[],"cost":{}} — TYPES ONLY, never
	// payloads. Populated by the responses handler; ImageCount precedent
	// (community column, overlay fills).
	ServiceTier  string         `gorm:"size:16;not null;default:''" json:"service_tier,omitempty"`
	ToolsUsed    datatypes.JSON `gorm:"default:null" json:"tools_used,omitempty"`
	SessionID    string         `gorm:"size:255;index" json:"session_id,omitempty"`
	TemplateID   *int64         `gorm:"index" json:"template_id,omitempty"`        // which prompt template assembled this request (NULL = none)
	ImageCount   *int64         `gorm:"default:null" json:"image_count,omitempty"` // image requests: number of images (NULL = non-image)
	ImageSize    *string        `gorm:"size:16" json:"image_size,omitempty"`       // image requests: e.g. "1024x1024"
	ImageQuality *string        `gorm:"size:16" json:"image_quality,omitempty"`    // image requests: e.g. "hd"

	// StreamEnd is how a stream request ended, one of the StreamEnd* values
	// below (migration 000151). Empty for a non-stream request, for a request
	// that failed before it could stream, and for rows written before the
	// column existed. A stream that broke off is a 200 row like a complete one
	// — this is what tells them apart.
	StreamEnd string `gorm:"size:32;not null;default:''" json:"stream_end,omitempty"`
	// TokensEstimated: at least one of the token counts is the gateway's
	// estimate, not a number the upstream reported (the cost is an estimate
	// too). false for rows written before the column existed, whatever they were.
	TokensEstimated bool `gorm:"not null;default:false" json:"tokens_estimated"`
	// Context quality analysis (docs/plans/2026-08-18-context-analysis-design.md §4.1).
	// NULL = unanalyzed (cache-hit or analysis failure), never 0.
	SystemTokens         *int           `gorm:"default:null" json:"system_tokens,omitempty"`
	HistoryTokens        *int           `gorm:"default:null" json:"history_tokens,omitempty"`
	QuestionTokens       *int           `gorm:"default:null" json:"question_tokens,omitempty"`
	ToolTokens           *int           `gorm:"default:null" json:"tool_tokens,omitempty"`
	ToolOutputTokens     *int           `gorm:"default:null" json:"tool_output_tokens,omitempty"`
	ContextWindow        *int           `gorm:"default:null" json:"context_window,omitempty"`
	ContextUtilizationBp *int           `gorm:"default:null" json:"context_utilization_bp,omitempty"`
	AnalysisFlags        *int           `gorm:"default:null" json:"analysis_flags,omitempty"`
	ContextSnapshot      datatypes.JSON `gorm:"default:null" json:"context_snapshot,omitempty"`
	// PricingDetail is how the mapping's pricing rules shaped this row's
	// cost (migration 000135): the list prices, the effective prices and the
	// rules in between. NULL for rows priced at the list price and for rows
	// written before the column existed. No gorm default on purpose: GORM
	// puts defaulted columns in RETURNING unconditionally, which defeats the
	// Omit that lets a migration test seed rows on the older schema.
	PricingDetail datatypes.JSON `json:"pricing_detail,omitempty"`
	// UpstreamRequestID is the request id the upstream response carried back
	// (x-request-id and the like; migration 000137) — supplier bills are
	// matched on it line by line. Empty = the upstream sent none, the row was
	// written before the column existed, or there was no upstream call
	// (response-cache HIT, gateway-side rejection).
	UpstreamRequestID string `gorm:"size:128;not null;default:''" json:"upstream_request_id,omitempty"`
	// PromptHash / LoopDepth are the per-row loop signals (migration 000138):
	// the request body's fingerprint (stream / stream_options / user dropped; a
	// hash only, content is never kept) and how many identical assistant
	// messages close the conversation (1 = none repeats, 0 = no conversation
	// structure). See service.LoopFingerprint; the loop scanner reads both.
	PromptHash string `gorm:"size:64;not null;default:''" json:"prompt_hash,omitempty"`
	LoopDepth  int    `gorm:"not null;default:0" json:"loop_depth"`
	// Routing trace (migration 000141): the routing rule this request hit
	// and the compute zone it was pinned to. A guardrail reroute leaves the
	// id 0 and names the guardrail rule "guardrail:<name>". Empty zone = the
	// request was free to go anywhere.
	RoutingRuleID   int64  `gorm:"not null;default:0" json:"routing_rule_id"`
	RoutingRuleName string `gorm:"size:64;not null;default:''" json:"routing_rule_name,omitempty"`
	RoutingZone     string `gorm:"size:32;not null;default:''" json:"routing_zone,omitempty"`
	// Classifier trace (migration 000144): the routing classifier that read
	// this request — its labels and confidence, or why it did not answer —
	// as a router.LabelTrace. ClassifierID is the same classifier's id, a
	// plain column so the stats page can select its rows without opening the
	// JSON; 0 = the request was not classified. NULL detail = not classified
	// or a row written before the column existed; no gorm default, for the
	// reason PricingDetail has none.
	ClassifierID     int64          `gorm:"not null;default:0" json:"classifier_id"`
	ClassifierDetail datatypes.JSON `json:"classifier_detail,omitempty"`
	// Attribution, recorded when the row is built and never rewritten after
	// (a key transfer or a team changing cost center moves later rows only):
	// the person behind the key — its holder, or the signed-in caller when
	// the request carries one — and the project, application and cost center
	// of the key's team the key was filed under. NULL = no such owner, or a
	// row written before the columns existed.
	UserID        *int64    `gorm:"index:idx_usage_logs_user_id,where:user_id IS NOT NULL" json:"user_id,omitempty"`
	ProjectID     *int64    `gorm:"index:idx_usage_logs_project_id,where:project_id IS NOT NULL" json:"project_id,omitempty"`
	ApplicationID *int64    `json:"application_id,omitempty"`
	CostCenterID  *int64    `gorm:"index:idx_usage_logs_cost_center_id,where:cost_center_id IS NOT NULL" json:"cost_center_id,omitempty"`
	CreatedAt     time.Time `gorm:"not null;index;uniqueIndex:idx_usage_logs_event_id_created_at,priority:2" json:"created_at"`
}

func (UsageLog) TableName() string { return "usage_logs" }

// Values of UsageLog.StreamEnd — how a stream request ended, on a 200 row.
const (
	// StreamEndCompleted: the upstream ended the stream with its terminal
	// marker and the whole answer went out. On the /v1/responses passthrough
	// lane the upstream's own error event counts as one: it is the upstream's
	// verdict on the turn, relayed as it came — not a stream that broke off.
	StreamEndCompleted = "completed"
	// StreamEndInterrupted: the stream broke off before its terminal marker —
	// the upstream cut it, went silent until a timeout, exceeded a cap, or
	// failed inside the stream with an error frame. The client was told with
	// a stream_interrupted event.
	StreamEndInterrupted = "interrupted"
	// StreamEndClientDisconnected: the client went away before the stream
	// ended, or a write to it failed.
	StreamEndClientDisconnected = "client_disconnected"
	// StreamEndGuardrailStopped: the output guardrail ended the stream. The
	// rule is in GuardrailRule.
	StreamEndGuardrailStopped = "guardrail_stopped"
)

// StreamEndOf names how a stream ended, for UsageLog.StreamEnd.
//
// terminal: the upstream's terminal marker arrived. guardrailStopped: the
// output guardrail ended the stream. clientGone: the client went away, or a
// write to it failed. A stream that is none of these broke off — the upstream
// cut it, went silent until a timeout, exceeded a cap, or carried an error
// frame. The guardrail's verdict comes first: a stream it ended is its doing,
// whoever left afterwards.
//
// The gateway's handlers and the console's playground both name their streams'
// ends with it.
func StreamEndOf(terminal, guardrailStopped, clientGone bool) string {
	switch {
	case guardrailStopped:
		return StreamEndGuardrailStopped
	case clientGone:
		return StreamEndClientDisconnected
	case terminal:
		return StreamEndCompleted
	default:
		return StreamEndInterrupted
	}
}
