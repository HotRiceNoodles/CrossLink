package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"context"
	"time"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

const maxCacheResponseSize = 10 << 20 // 10MB max cached response

type responseCapture struct {
	gin.ResponseWriter
	body bytes.Buffer
}

func (w *responseCapture) Write(data []byte) (int, error) {
	if w.body.Len() < maxCacheResponseSize {
		w.body.Write(data)
	}
	return w.ResponseWriter.Write(data)
}

func (w *responseCapture) WriteString(s string) (int, error) {
	if w.body.Len() < maxCacheResponseSize {
		w.body.WriteString(s)
	}
	return w.ResponseWriter.WriteString(s)
}

// CacheHitBiller bills one semantic-cache HIT: it must produce exactly one
// durable usage row (cache_hit=true) through the same submit pipeline the
// handlers use. Wired in app.go to handler.NewCacheHitBiller. cost is the
// HIT's priced cost — the row and the budget settle carry the same number.
type CacheHitBiller func(c *gin.Context, cached *service.CacheEntry, cost service.CacheCost)

// CacheRouteDecider is the routing rules' verdict on one request's model;
// *router.RuleEngine implements it.
type CacheRouteDecider interface {
	Decide(ctx context.Context, modelName string, orgID int64) router.RoutingDecision
}

// The mapping's list prices behind the effective input_price / output_price a
// handler publishes, per 1000 tokens. A handler whose route a pricing rule
// priced puts them on the request context (PublishListPrices); the entry's
// snapshot keeps them beside the effective ones, so a HIT's billing lines
// still name the list price. A route no rule priced has none on the context:
// its effective prices already are the list prices.
const (
	listInputPriceKey  = "list_input_price"
	listOutputPriceKey = "list_output_price"
)

// PublishListPrices puts the mapping's list prices of a priced route on the
// request context for the response cache's snapshot (see Cache).
func PublishListPrices(c *gin.Context, listIn, listOut float64) {
	c.Set(listInputPriceKey, listIn)
	c.Set(listOutputPriceKey, listOut)
}

// cachePricingKey holds the prompt-cache pricing a handler settled a non-stream
// answer under (PublishCachePricing): the entry's snapshot keeps it, and a HIT
// of that answer gives its prompt-cache tokens the same pricing.
const cachePricingKey = "cache_pricing"

// PublishCachePricing puts the prompt-cache pricing of a non-stream answer on
// the request context for the response cache's snapshot (see Cache).
func PublishCachePricing(c *gin.Context, pricing service.CachePricing) {
	c.Set(cachePricingKey, pricing)
}

// cachePricingOf reads it back; the zero pricing when the handler published none.
func cachePricingOf(c *gin.Context) (pricing service.CachePricing) {
	if v, ok := c.Get(cachePricingKey); ok {
		pricing, _ = v.(service.CachePricing)
	}
	return pricing
}

// Cache returns a middleware that caches non-streaming responses in Redis via CacheService.
// It must be mounted INNERMOST (after BudgetCheck/TPM/ReportBudgetUsage, just
// before the handlers): a cache HIT still passes admission control and is
// billed and budget-settled like any served request (r63 probe defect: 40
// identical 200s, only the populating MISS was billed — HITs aborted the
// chain above BudgetCheck and served free of charge, invisible to
// usage_logs and to budget enforcement).
// Pass nil cacheSvc to disable caching (Community mode).
// guardrailSvc may be nil (guardrails disabled); when present, every cache HIT
// is re-checked against the CURRENT response-direction guardrail policy — a
// block (or a mask that would rewrite the body) bypasses the cache and falls
// through to the upstream pipeline, so a stale cached response can never leak
// content that today's policy forbids.
// rules may be nil (no routing rules). When present, the rules' verdict is
// part of the cache key, so an answer produced under one routing decision is
// never served for a request the rules route differently (000141).
func Cache(cacheSvc service.CacheServiceInterface, cp crypto.CryptoProvider, guardrailSvc *guardrail.GuardrailService, billHit CacheHitBiller, rules CacheRouteDecider) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Tokens are scoped to this request; semantic cache entries cannot be
		// reused without the private mapping and must never store restored PII.
		if vault := guardrail.PIIVaultFromContext(c.Request.Context()); vault != nil && vault.Active() {
			c.Header("X-Cache", "BYPASS-PII")
			c.Next()
			return
		}
		if cacheSvc == nil {
			c.Next()
			return
		}
		hitStart := time.Now()

		if !cacheSvc.IsEnabled() {
			c.Next()
			return
		}

		if c.Request.Method != http.MethodPost {
			c.Next()
			return
		}

		// Skip non-cacheable endpoints before reading body
		path := c.Request.URL.Path
		if path == "/v1/images/generations" ||
			strings.HasPrefix(path, "/v1/videos") ||
			strings.HasPrefix(path, "/v1/audio") ||
			strings.HasPrefix(path, "/v1/batch") ||
			strings.HasPrefix(path, "/v1/responses") {
			c.Next()
			return
		}

		bodyBytes := GetBodyBytes(c)
		if bodyBytes == nil {
			var err error
			bodyBytes, err = io.ReadAll(io.LimitReader(c.Request.Body, int64(cacheSvc.MaxBodySize())))
			if err != nil {
				c.Next()
				return
			}
			c.Request.Body.Close()
			c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		probe := RequestProbeFor(c, bodyBytes)
		if !probe.Valid {
			c.Next()
			return
		}
		if probe.Stream {
			c.Next()
			return
		}

		// An explicit X-Idempotency-Key hands replay semantics to the
		// handler's idempotency layer (bill exactly once per event). The
		// semantic cache must not intercept it: an identical body under the
		// same idem key is a REPLAY, not a new serving — a HIT here would
		// re-bill what the idem layer guarantees to bill once.
		if c.GetHeader("X-Idempotency-Key") != "" {
			c.Next()
			return
		}

		// Phase-1 effort (checklist §6.2): effort-carrying requests bypass the
		// cache read AND write. The key hashes the body (different efforts
		// never collide) but does not reflect AUTHORIZATION state — a route
		// deauthorization or candidate switch must not keep serving a cached
		// result the current policy would not execute. Key-side authorization
		// versioning is the Phase-2 evolution. The admission middleware (earlier
		// in the chain) guarantees the envelope is set when we get here.
		if v, ok := c.Get(AdmissionEnvelopeKey); ok {
			if env, valid := v.(*domain.ProtocolExtensions); valid && service.RequestCarriesEffort(env) {
				c.Header("X-Cache", "BYPASS-EFFORT")
				c.Next()
				return
			}
		}

		ctx := c.Request.Context()

		modelTTL, disabled := cacheSvc.GetModelCacheConfig(ctx, probe.Model)
		if disabled {
			c.Header("X-Cache", "BYPASS")
			c.Next()
			return
		}

		ttl := cacheSvc.GetTTLForEndpoint(c.Request.URL.Path)
		if modelTTL > 0 {
			ttl = modelTTL
		}

		// The routing rules' verdict rides the key (000141): a rule may match
		// on what the body does not carry — a task-tag header, the caller — so
		// two requests with one body can be routed to different models or
		// zones. Decide pins its zone and memoizes on the request exactly as
		// the resolver's own call after a MISS would; the handler then sees one
		// decision. A request no rule matched keeps its historical key.
		var decision router.RoutingDecision
		if rules != nil {
			decision = rules.Decide(ctx, probe.Model, c.GetInt64("org_id"))
		}

		key := buildCacheKey(c.Request.URL.Path, bodyBytes, c, cp, decision)

		cached, ok := cacheSvc.Get(ctx, key)
		bypassUnpriced := ok && cached != nil && !cached.Priced
		if bypassUnpriced {
			// Legacy entry cached before price snapshots existed: a serving
			// from it cannot be billed (no prices to settle against) — a
			// declared zero-cost grace period is NOT acceptable (r65
			// review). Fall through to the upstream pipeline instead: the
			// request re-executes and re-bills at today's prices, and the
			// capture below overwrites the entry with a priced snapshot. A
			// genuine zero-price model is Priced=true and serves normally.
			c.Header("X-Cache", "BYPASS-UNPRICED")
			RecordCacheBypassUnpriced(probe.Model)
		}
		if ok && cached != nil && !bypassUnpriced {
			if !cacheHitPassesGuardrail(c, guardrailSvc, cached.Body, path, probe.Model) {
				// Today's response policy rejects (or wants to mask) the
				// cached body: fall through to the upstream pipeline so the
				// content is regenerated under the current rules. The stale
				// entry is never served.
				c.Header("X-Cache", "BYPASS-GUARDRAIL")
				c.Next()
				return
			}
			c.Header("X-Cache", "HIT")
			// The entry was produced under this very decision (it is part of
			// the key): the HIT's ledger row and headers name the rule and the
			// zone, as the served request's do.
			noteRoutingTrace(c, decision.Trace())
			c.Header("Content-Type", "application/json")
			c.Status(http.StatusOK)
			c.Writer.Write(cached.Body)
			c.Set("model", probe.Model)
			c.Set("provider", "cache")
			c.Set("cache_hit", true)
			if cached.InputTokens > 0 || cached.OutputTokens > 0 {
				c.Set("input_tokens", cached.InputTokens)
				c.Set("output_tokens", cached.OutputTokens)
			}
			// The prompt-cache tokens the request that filled the entry was
			// billed for — parts of that input.
			c.Set("cache_read_tokens", cached.CacheRead())
			c.Set("cache_creation_tokens", cached.CacheCreation())
			c.Set("cache_creation_1h_tokens", cached.CacheCreation1h())
			// Restore the billing snapshot so the unwinding settle middleware
			// (ReportBudgetUsage) prices the HIT exactly like the request that
			// populated the entry. Without prices the settle would compute
			// cost 0 and skip — the HIT would again be unbilled.
			if cached.InputPrice > 0 || cached.OutputPrice > 0 {
				c.Set("input_price", cached.InputPrice)
				c.Set("output_price", cached.OutputPrice)
			}
			// Price the HIT once for both consumers — the ledger row the biller
			// writes and the budget settle, which prefers the precomputed "cost"
			// over tokens × prices: the entry's token counts at its price
			// snapshot, the prompt-cache tokens at the pricing the request that
			// filled the entry gave them, × the mapping's HIT multiplier
			// (1 = list price unless the mapping opts in).
			cc := cached.HitCost(cacheSvc.GetCacheHitMultiplier(ctx, probe.Model))
			c.Set("cost", cc.Cost)
			// One durable ledger row per served HIT, before the abort cuts
			// the chain down to the handlers (the row submit itself is
			// WAL-first and never blocks on this response path).
			if billHit != nil {
				c.Set("cache_hit_latency_ms", time.Since(hitStart).Milliseconds())
				billHit(c, cached, cc)
			}
			RecordCacheHit(probe.Model)
			c.Abort()
			return
		}

		if !bypassUnpriced {
			c.Header("X-Cache", "MISS")
			RecordCacheMiss(probe.Model)
		}

		// NOTE: Thundering herd risk on cache miss — concurrent identical requests
		// will all hit the upstream provider. For this use case (LLM API proxy),
		// occasional thundering herd is acceptable because cache TTL is long (5–60 min)
		// and request volume per key is typically low. A singleflight approach was
		// considered but is complex to implement correctly with gin.Context's c.Next().

		capture := &responseCapture{ResponseWriter: c.Writer}
		c.Writer = capture
		c.Next()

		if capture.Status() == http.StatusOK && capture.body.Len() > 0 {
			// Snapshot the serving prices the handler just published on the
			// context, so future HITs of this entry re-bill at the same
			// prices (entries from price-less responses keep zeros: their
			// HITs settle cost 0 until TTL ages them out).
			inPrice, _ := c.Get("input_price")
			outPrice, _ := c.Get("output_price")
			ip, _ := inPrice.(float64)
			op, _ := outPrice.(float64)
			// The token counts the handler booked go with them: for a side the
			// answer reports no usage for, that is the gateway's estimate, and
			// this request was billed on it. An entry that kept only what the
			// answer says billed every HIT of such an answer 0 tokens, 0 cost.
			inTok, _ := c.Get("input_tokens")
			outTok, _ := c.Get("output_tokens")
			it, _ := inTok.(int)
			ot, _ := outTok.(int)
			// The mapping's list prices behind them, where a pricing rule
			// priced the route (PublishListPrices); 0 where none did.
			listIn, _ := c.Get(listInputPriceKey)
			listOut, _ := c.Get(listOutputPriceKey)
			lip, _ := listIn.(float64)
			lop, _ := listOut.(float64)
			// What the request was billed for its prompt-cache tokens, and the
			// pricing it gave them: a HIT re-bills them the same way, so a hit
			// of an answer that read most of its input from the prompt cache
			// costs what that answer cost, not every input token at the plain
			// price.
			promptCache := service.PromptCacheOf(c.GetInt("cache_read_tokens"), c.GetInt("cache_creation_tokens"),
				c.GetInt("cache_creation_1h_tokens"), cachePricingOf(c))
			if err := cacheSvc.Set(ctx, key, probe.Model, c.Request.URL.Path, capture.body.Bytes(), ttl, ip, op, lip, lop, it, ot, promptCache); err != nil {
				slog.Warn("cache set failed", "error", err)
			}
		}
	}
}

// carriedBetaTokens returns the anthropic-beta value admission carries on the
// request's envelope ("" when none): the open inbound list forwards every
// token to the upstream, in this normalized form — trimmed, deduped.
func carriedBetaTokens(c *gin.Context) string {
	if v, ok := c.Get(AdmissionEnvelopeKey); ok {
		if ext, valid := v.(*domain.ProtocolExtensions); valid && ext != nil {
			return ext.Headers["anthropic-beta"]
		}
	}
	return ""
}

// buildCacheKey generates a deterministic cache key from the request path, body, caller identity,
// the carried anthropic-beta tokens and the routing rules' verdict.
// Excludes non-semantic fields: stream, stream_options, user.
// Includes api_key_id or user_id to prevent cross-user cache poisoning.
//
// The beta header is not part of the body, so it rides the key explicitly:
// tokens can change what the upstream does with an otherwise identical body
// (context management, 1M context, token accounting), and a response
// generated under one set must not be served for another. A request without
// beta tokens keeps its historical key, so existing entries stay valid.
//
// The routing verdict rides the key the same way: the rule, its action and
// target, the zone in effect and the rule (or guardrail) that pinned it decide
// which model and which channels answer — an answer produced under another
// verdict is another request's answer. The verdict is hashed on its own, so
// a rule name cannot blur the line between the prefix and the body. A request
// no rule matched keeps its historical key.
func buildCacheKey(path string, body []byte, c *gin.Context, cp crypto.CryptoProvider, decision router.RoutingDecision) string {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil {
		return "cl:cache:" + cp.HashHex(body)
	}
	delete(raw, "stream")
	delete(raw, "stream_options")
	delete(raw, "user")
	delete(raw, "x_context") // defensive: ContextAssembler already strips it pre-cache

	canonical, _ := json.Marshal(raw)

	// Include caller identity to isolate cache between users
	var identity string
	if keyID, exists := c.Get("api_key_id"); exists {
		if id, ok := keyID.(int64); ok {
			identity = fmt.Sprintf("key:%d", id)
		}
	}
	if identity == "" {
		if userID, exists := c.Get("user_id"); exists {
			if id, ok := userID.(int64); ok {
				identity = fmt.Sprintf("user:%d", id)
			}
		}
	}

	input := path + "\n" + identity + "\n"
	if beta := carriedBetaTokens(c); beta != "" {
		input += "anthropic-beta: " + beta + "\n"
	}
	if decision != (router.RoutingDecision{}) {
		verdict := fmt.Sprintf("%d\x00%s\x00%s\x00%d\x00%s\x00%s", decision.RuleID, decision.Action, decision.Target,
			decision.ZoneRuleID, decision.ZoneRuleName, decision.Zone)
		input += "route: " + cp.HashHex([]byte(verdict)) + "\n"
	}
	return "cl:cache:" + cp.HashHex(append([]byte(input), canonical...))
}

// noteRoutingTrace records a routing decision where the usage rows and the
// response headers read it — the keys the handler writes after a resolve.
// A request no rule matched and nothing pinned is left untouched.
func noteRoutingTrace(c *gin.Context, trace router.RoutingTrace) {
	if trace == (router.RoutingTrace{}) {
		return
	}
	c.Set(RoutingRuleIDKey, trace.RuleID)
	c.Set(RoutingRuleNameKey, trace.Rule)
	c.Set(RoutingZoneKey, trace.Zone)
	if trace.Zone != "" {
		c.Header("X-CrossLink-Routing-Zone", trace.Zone)
	}
	if trace.Rule != "" {
		c.Header("X-CrossLink-Routing-Rule", trace.Rule)
	}
}

// cacheHitPassesGuardrail re-checks a cached response body against the current
// response-direction policy. True when guardrails are off or the body passes
// (log-only); false when the body is blocked, needs masking, or the check
// failed under fail-closed — in all those cases the cache must not be served.
func cacheHitPassesGuardrail(c *gin.Context, svc *guardrail.GuardrailService, body []byte, path, model string) bool {
	if svc == nil || !svc.IsEnabled() {
		return true
	}
	text := extractCachedResponseText(body, path)
	if text == "" {
		return true
	}
	var apiKeyID, teamID int64
	if key := GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	orgID := c.GetInt64("org_id")

	guardCtx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(svc.ResponseBudgetMs())*time.Millisecond)
	defer cancel()
	result, err := svc.Check(guardCtx, &guardrail.CheckRequest{
		Content:   text,
		Direction: guardrail.DirectionResponse,
		Model:     model,
		APIKeyID:  apiKeyID,
		TeamID:    teamID,
		OrgID:     orgID,
	})
	if err != nil {
		if svc.IsFailOpen() {
			slog.Warn("guardrail: cache-hit recheck failed, fail-open (serving cache)", "error", err)
			return true
		}
		slog.Error("guardrail: cache-hit recheck failed, bypassing cache", "error", err)
		return false
	}
	if result == nil {
		return true
	}
	if result.Action == "log" && result.RuleName != "" {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", result.RuleName)
	}
	if result.Truncated {
		c.Header("X-Guardrail-Coverage", "partial")
		c.Set("guardrail_truncated", true)
	}
	// Mask results are also bypassed: correctly rewriting the cached body is
	// not possible here without duplicating handler masking, so the request
	// regenerates through the full pipeline.
	if result.Blocked || result.Action == "mask" {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", result.RuleName)
		return false
	}
	return true
}

// extractCachedResponseText pulls the checkable text (message content,
// reasoning, tool-call arguments — all choices) out of a cached non-stream
// response body for chat/completions and messages formats.
func extractCachedResponseText(body []byte, path string) string {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	var parts []string
	if strings.HasSuffix(path, "/v1/chat/completions") {
		var choices []struct {
			Message struct {
				Content          json.RawMessage `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"` // the same text under newer vLLM builds' name
				ToolCalls        []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		}
		if json.Unmarshal(root["choices"], &choices) != nil {
			return ""
		}
		for _, ch := range choices {
			if s, ok := guardrail.RawString(ch.Message.Content); ok && s != "" {
				parts = append(parts, s)
			} else {
				var contentParts []map[string]json.RawMessage
				if json.Unmarshal(ch.Message.Content, &contentParts) == nil {
					for _, p := range contentParts {
						if t, ok := guardrail.RawString(p["text"]); ok && t != "" {
							parts = append(parts, t)
						}
					}
				}
			}
			if ch.Message.ReasoningContent != "" {
				parts = append(parts, ch.Message.ReasoningContent)
			} else if ch.Message.Reasoning != "" {
				parts = append(parts, ch.Message.Reasoning)
			}
			for _, tc := range ch.Message.ToolCalls {
				if tc.Function.Arguments != "" {
					parts = append(parts, tc.Function.Arguments)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	if strings.HasSuffix(path, "/v1/messages") {
		var resp struct {
			Content []struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				Thinking string          `json:"thinking"`
				Input    json.RawMessage `json:"input"`
			} `json:"content"`
		}
		if json.Unmarshal(root["content"], &resp.Content) != nil && root["content"] == nil {
			return ""
		}
		for _, b := range resp.Content {
			switch b.Type {
			case "text":
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			case "thinking":
				if b.Thinking != "" {
					parts = append(parts, b.Thinking)
				}
			case "tool_use":
				if len(b.Input) > 0 {
					parts = append(parts, string(b.Input))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
