package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/loopthrottle"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// incrExpireScript atomically increments and sets TTL only on first increment.
// Returns the new count after increment.
var incrExpireScript = redis.NewScript(`
	local count = redis.call('INCR', KEYS[1])
	if count == 1 then
		redis.call('EXPIRE', KEYS[1], ARGV[1])
	end
	return count
`)

// keyRPMThrottleScript increments the key's RPM counter and, in the same call,
// folds in the loop throttle (package loopthrottle): when the scanner flagged
// this key, the effective limit is the lower of the configured RPM and the
// throttled RPM — never higher (a throttle above the configured limit does
// not widen it).
// KEYS[1] = RPM counter, KEYS[2] = loop throttle key.
// ARGV[1] = counter TTL, ARGV[2] = the key's configured RPM; 0 = none of its
// own, in which case only the throttle can bind it.
// Returns {count, effective_limit, throttle_ttl}: effective_limit 0 means
// nothing binds the key; throttle_ttl > 0 only when the throttle is the
// binding cap, so a rejection knows its Retry-After without a second round
// trip. Without the throttle key the script behaves exactly like
// incrExpireScript.
var keyRPMThrottleScript = redis.NewScript(`
	local count = redis.call('INCR', KEYS[1])
	if count == 1 then
		redis.call('EXPIRE', KEYS[1], ARGV[1])
	end
	local limit = tonumber(ARGV[2])
	local ttl = 0
	local throttled = redis.call('GET', KEYS[2])
	if throttled then
		local cap = tonumber(throttled) or 0
		if cap > 0 and (limit <= 0 or cap < limit) then
			limit = cap
			ttl = redis.call('TTL', KEYS[2])
		end
	end
	if limit <= 0 then
		return {count, 0, 0}
	end
	return {count, limit, ttl}
`)

// incrByExpireScript atomically increments by N and sets TTL only on first
// increment. A negative delta on a missing/expired key is a no-op: settlement
// refunds must not resurrect an expired counter with a negative value (which
// would grant free headroom in the new window).
var incrByExpireScript = redis.NewScript(`
	local delta = tonumber(ARGV[1])
	if delta < 0 and redis.call('EXISTS', KEYS[1]) == 0 then
		return 0
	end
	local count = redis.call('INCRBY', KEYS[1], delta)
	if count == delta then
		redis.call('EXPIRE', KEYS[1], ARGV[2])
	end
	return count
`)

// reserveTPMAtomicScript atomically reserves tokens and checks the limit.
// If over limit, the reservation is rolled back via DECRBY.
// KEYS[1] = TPM counter key
// ARGV[1] = reservation amount (tokens to reserve)
// ARGV[2] = TPM limit
// ARGV[3] = window TTL in seconds
// Returns: {current_count, 1=allowed or 0=rejected}
var reserveTPMAtomicScript = redis.NewScript(`
	local reservation = tonumber(ARGV[1])
	local limit = tonumber(ARGV[2])
	local ttl = tonumber(ARGV[3])
	local new_count = redis.call('INCRBY', KEYS[1], reservation)
	if new_count == reservation then
		redis.call('EXPIRE', KEYS[1], ttl)
	end
	if new_count > limit then
		redis.call('DECRBY', KEYS[1], reservation)
		return {new_count - reservation, 0}
	end
	return {new_count, 1}
`)

// tpmReservations tracks per-level TPM reservations for the current request.
// Used by ReportTokens to adjust counters from reservation to actual usage.
type tpmReservations struct {
	Key  int // tokens reserved at key level (0 = no reservation)
	Team int // tokens reserved at team level (0 = no reservation)
	Org  int // tokens reserved at org level (0 = no reservation)
}

// tpmWindowTTLSeconds is the Redis TTL for every TPM counter — one minute,
// the length a TPM limit is stated in, and the window RPM already counts in.
// Reservation AND settlement must use the same value: a shorter settlement
// TTL lets window-edge keys expire early and under-count.
//
// It was 120 seconds, and the limit was still "per minute": a client that
// kept sending was held to one minute's tokens per two minutes — half of what
// it was allowed — while one that paused for two minutes between bursts got
// the whole allowance every time. Like every fixed window, a minute's
// boundary lets a little more than one minute's tokens through in a short
// span (at most twice the limit, across the boundary); RPM has the same edge.
const tpmWindowTTLSeconds = 60

// refundTPMReservation rolls back a reservation using the negative-delta-safe
// script (no-op on a missing/expired key) with the same window TTL as the
// reservation itself.
func refundTPMReservation(ctx context.Context, rdb *redis.Client, key string, reservation int) {
	if _, err := incrByExpireScript.Run(ctx, rdb, []string{key}, -reservation, tpmWindowTTLSeconds).Result(); err != nil {
		slog.Warn("tpm reservation refund failed", "key", key, "error", err)
	}
}

// RateLimitProvider supplies effective rate-limit defaults at request time
// (runtime settings snapshot — DB row > yaml). Satisfied by *settings.Provider.
type RateLimitProvider interface {
	RateLimit() config.RateLimitConfig
}

// staticRateLimit adapts boot-time values to the provider interface (legacy
// constructors).
type staticRateLimit struct{ cfg config.RateLimitConfig }

func (s staticRateLimit) RateLimit() config.RateLimitConfig { return s.cfg }

func RateLimit(rdb *redis.Client, rpm int, teamCache *TeamCache, orgCache *OrgCache) gin.HandlerFunc {
	return rateLimit(rdb, staticRateLimit{config.RateLimitConfig{RPM: rpm}}, teamCache, orgCache)
}

// RateLimitFromProvider is the hot-reload variant: the RPM default is read
// per request, so PUT /system/config takes effect without a restart.
func RateLimitFromProvider(rdb *redis.Client, p RateLimitProvider, teamCache *TeamCache, orgCache *OrgCache) gin.HandlerFunc {
	return rateLimit(rdb, p, teamCache, orgCache)
}

func rateLimit(rdb *redis.Client, p RateLimitProvider, teamCache *TeamCache, orgCache *OrgCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		// A global RPM of 0 disables the global counter only. Per-key / team /
		// org limits are set on their own rows and stay in force: the install
		// guide tells multi-tenant deployments to keep this at 0 and quota
		// per key instead.
		rpm := p.RateLimit().RPM

		// Per-key rate limiting: use api_key_id if available, fallback to IP
		// WARNING: c.ClientIP() trusts X-Forwarded-For when TrustedProxies is configured.
		// Ensure gin.Engine.SetTrustedProxies() is set correctly to prevent IP spoofing
		// that could bypass rate limits. When TrustedProxies is empty, ClientIP() uses
		// the direct connection IP (RemoteAddr), which is safe.
		// An IPv6 client counts under its /64 (rateLimitAddr).
		limitKey := rateLimitAddr(c.ClientIP())
		apiKey := GetAPIKeyFromContext(c)
		if keyID, exists := c.Get("api_key_id"); exists {
			if id, ok := keyID.(int64); ok && id > 0 {
				if apiKey != nil && apiKey.RPMLimit > 0 {
					if isKeyRateLimitedWithHeaders(c, rdb, fmt.Sprintf("ratelimit:key:%d", id), keyThrottleKey(id), apiKey.RPMLimit) {
						return
					}
				} else if loopthrottle.Enabled() {
					limitKey = fmt.Sprintf("key:%d", id)
					// No RPM limit of its own: the throttle is the only thing
					// that can bind this key, so it is worth a Redis call only
					// while throttling is switched on.
					if isKeyRateLimitedWithHeaders(c, rdb, loopthrottle.RPMKey(id), loopthrottle.Key(id), 0) {
						return
					}
				} else {
					limitKey = fmt.Sprintf("key:%d", id)
				}
			}
		}

		// Admin routes (JWT auth): use user_id instead of IP
		if apiKey == nil {
			if userID, exists := c.Get("user_id"); exists {
				if id, ok := userID.(int64); ok && id > 0 {
					limitKey = fmt.Sprintf("admin:%d", id)
				}
			}
		}

		// Global per-key/IP rate limiting (only if configured and the per-key
		// override didn't apply)
		if rpm > 0 && (apiKey == nil || apiKey.RPMLimit <= 0) {
			if isRateLimitedWithHeaders(c, rdb, fmt.Sprintf("ratelimit:%s", limitKey), rpm) {
				return
			}
		}

		// Team-level RPM limiting (API key or JWT admin routes)
		teamID := resolveTeamID(c, apiKey)
		if teamID > 0 {
			team := teamCache.Get(c.Request.Context(), teamID)
			if team != nil && team.RPMLimit > 0 {
				if isRateLimitedWithHeaders(c, rdb, fmt.Sprintf("ratelimit:team:%d", team.ID), team.RPMLimit) {
					return
				}
			}
		}

		// Org-level RPM limiting
		if orgCache != nil {
			if orgID := c.GetInt64("org_id"); orgID != 0 {
				org := orgCache.Get(c.Request.Context(), orgID)
				if org != nil && org.RPMLimit > 0 {
					if isRateLimitedWithHeaders(c, rdb, fmt.Sprintf("ratelimit:org:%d", org.ID), org.RPMLimit) {
						return
					}
				}
			}
		}

		c.Next()
	}
}

// estimateTokens estimates the total token count from the request body.
// Returns the sum of estimated input tokens (from messages/prompt content)
// plus an output token estimate (from max_tokens or a default of 1024).
// Returns 0 if the body cannot be parsed.
//
// It serves both wire protocols: message content may be a string or an array
// (OpenAI text parts, Anthropic content blocks), and a decode that only
// accepted strings used to yield 0 — the bare default reservation — for every
// multimodal / Anthropic-protocol request.
func estimateTokens(c *gin.Context) int {
	bodyBytes := GetBodyBytes(c)
	if bodyBytes == nil {
		return 0
	}

	// Responses API uses input (string or array) + instructions + max_output_tokens,
	// not messages/max_tokens. Handle it separately.
	if c.Request != nil && strings.HasPrefix(c.Request.URL.Path, "/v1/responses") {
		return estimateResponsesTokens(bodyBytes)
	}

	var probe struct {
		Prompt   string          `json:"prompt"`
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			Reasoning        string          `json:"reasoning"` // the same text under newer vLLM builds' name
			ToolCalls        []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		MaxTokens           int             `json:"max_tokens"`
		MaxCompletionTokens int             `json:"max_completion_tokens"`
		Tools               json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(bodyBytes, &probe) != nil {
		return 0
	}

	total := 0
	if probe.Prompt != "" {
		total += token.Estimate(probe.Prompt)
	}
	total += estimateContentTokens(probe.System)
	for _, m := range probe.Messages {
		total += estimateContentTokens(m.Content)
		total += token.Estimate(m.ReasoningContent) + token.Estimate(m.Reasoning)
		for _, tc := range m.ToolCalls {
			total += token.Estimate(tc.Function.Arguments)
		}
	}
	total += toolsTokens(probe.Tools)
	if total == 0 {
		return 0
	}

	// max_completion_tokens is OpenAI's newer name for max_tokens.
	maxTokens := probe.MaxTokens
	if probe.MaxCompletionTokens > maxTokens {
		maxTokens = probe.MaxCompletionTokens
	}
	total += outputTokenReservation(maxTokens)
	return total
}

// estimateContentTokens counts the text a content field carries: a string, or
// an array of blocks — OpenAI text parts and Anthropic text / thinking /
// tool_use input / tool_result content alike. Media parts contribute nothing.
func estimateContentTokens(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return token.Estimate(s)
	}
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		Input    json.RawMessage `json:"input"`
		Content  json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return 0
	}
	n := 0
	for _, b := range blocks {
		switch b.Type {
		case "tool_use":
			n += token.Estimate(string(b.Input))
		case "tool_result":
			n += estimateContentTokens(b.Content)
		default:
			n += token.Estimate(b.Text) + token.Estimate(b.Thinking)
		}
	}
	return n
}

// toolsTokens estimates what a request's tool definitions cost in prompt
// tokens: names, descriptions and schemas all reach the model. They were not
// counted at all, and a request carrying twenty long tools reserved as if it
// carried none. Both wire shapes are read: flat (Messages, Responses) and the
// chat one, where the definition sits under "function".
func toolsTokens(raw json.RawMessage) int {
	if len(raw) == 0 || raw[0] != '[' {
		return 0
	}
	var tools []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		InputSchema json.RawMessage `json:"input_schema"`
		Function    json.RawMessage `json:"function"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return 0
	}
	n := 0
	for _, t := range tools {
		if len(t.Function) > 0 {
			n += toolsTokens(json.RawMessage("[" + string(t.Function) + "]"))
			continue
		}
		n += token.Estimate(t.Name) + token.Estimate(t.Description) +
			token.Estimate(string(t.Parameters)) + token.Estimate(string(t.InputSchema))
	}
	return n
}

// outputTokenReservation estimates the output-token portion of a TPM reservation.
// TPM is a rate-shaping quota reconciled to actual usage by ReportTokens, so
// reserving the full max_tokens (worst case) systematically overestimates
// concurrent in-flight demand and rejects requests whose actual usage fits.
// Reserve half the requested cap, bounded — under-reservation self-corrects at
// settlement, over-reservation causes spurious 429s.
func outputTokenReservation(maxTokens int) int {
	if maxTokens <= 0 {
		return 512
	}
	half := maxTokens / 2
	if half > 8192 {
		half = 8192
	}
	return half
}

// estimateResponsesTokens estimates TPM reservation for a Responses API body.
// input is polymorphic (string or array of message / function_call /
// function_call_output items; a message item may omit "type").
func estimateResponsesTokens(bodyBytes []byte) int {
	var probe struct {
		Input           json.RawMessage `json:"input"`
		Instructions    string          `json:"instructions"`
		MaxOutputTokens int             `json:"max_output_tokens"`
		Tools           json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(bodyBytes, &probe) != nil {
		return 0
	}
	total := 0
	if probe.Instructions != "" {
		total += token.Estimate(probe.Instructions)
	}
	total += toolsTokens(probe.Tools)
	if len(probe.Input) > 0 {
		var s string
		if json.Unmarshal(probe.Input, &s) == nil && probe.Input[0] == '"' {
			total += token.Estimate(s)
		} else {
			var items []struct {
				Type      string          `json:"type"`
				Content   json.RawMessage `json:"content"`
				Output    string          `json:"output"`
				Arguments string          `json:"arguments"`
			}
			if json.Unmarshal(probe.Input, &items) == nil {
				for _, it := range items {
					// {"role":…,"content":…} without "type" is a message too.
					if it.Type == "message" || it.Type == "" {
						total += estimateContentTokens(it.Content)
					}
					if it.Type == "function_call_output" {
						total += token.Estimate(it.Output)
					}
					if it.Type == "function_call" {
						total += token.Estimate(it.Arguments)
					}
				}
			}
		}
	}
	if total == 0 {
		return 0
	}
	total += outputTokenReservation(probe.MaxOutputTokens)
	return total
}

// isNonTokenEndpoint reports gateway paths whose handlers do not account chat
// tokens (models, images, audio, embeddings, batch, video). TPMLimit skips these so the
// default 2000-token reservation is not silently leaked per request.
func isNonTokenEndpoint(path string) bool {
	return strings.HasPrefix(path, "/v1/models") ||
		strings.HasPrefix(path, "/v1/videos") ||
		strings.HasPrefix(path, "/v1/images/") ||
		strings.HasPrefix(path, "/v1/audio/") ||
		strings.HasPrefix(path, "/v1/embeddings") ||
		strings.HasPrefix(path, "/v1/batch") ||
		strings.HasPrefix(path, "/v1/batches")
}

func TPMLimit(rdb *redis.Client, tpm int, teamCache *TeamCache, orgCache *OrgCache, reservationAmount int, failClosed bool) gin.HandlerFunc {
	return tpmLimit(rdb, staticRateLimit{config.RateLimitConfig{
		TPM:         tpm,
		Reservation: reservationAmount,
		FailClosed:  failClosed,
	}}, teamCache, orgCache)
}

// TPMLimitFromProvider is the hot-reload variant: TPM default, reservation
// floor, and fail-closed mode are read per request.
func TPMLimitFromProvider(rdb *redis.Client, p RateLimitProvider, teamCache *TeamCache, orgCache *OrgCache) gin.HandlerFunc {
	return tpmLimit(rdb, p, teamCache, orgCache)
}

func tpmLimit(rdb *redis.Client, p RateLimitProvider, teamCache *TeamCache, orgCache *OrgCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		rl := p.RateLimit()
		limit := rl.TPM
		failClosed := rl.FailClosed
		defaultReservation := rl.Reservation
		if defaultReservation <= 0 {
			defaultReservation = 2000
		}
		// Skip TPM for non-chat endpoints that have no chat-token accounting.
		// These handlers report 0 tokens; without the skip each request would
		// reserve defaultReservation (2000) tokens that never get reconciled,
		// silently draining the TPM budget.
		if isNonTokenEndpoint(c.Request.URL.Path) {
			c.Set("tpm_key", "")
			c.Set("tpm_reservations", &tpmReservations{})
			c.Next()
			return
		}

		res := &tpmReservations{}
		// WARNING: See RateLimit() comment about TrustedProxies and ClientIP().
		tpmKey := rateLimitAddr(c.ClientIP())
		apiKey := GetAPIKeyFromContext(c)
		if apiKey != nil && apiKey.TPMLimit > 0 {
			limit = apiKey.TPMLimit
		}
		if keyID, exists := c.Get("api_key_id"); exists {
			if id, ok := keyID.(int64); ok && id > 0 {
				tpmKey = fmt.Sprintf("tpm:key:%d", id)
			}
		}

		// Admin routes (JWT auth): use user_id instead of IP
		if apiKey == nil {
			if userID, exists := c.Get("user_id"); exists {
				if id, ok := userID.(int64); ok && id > 0 {
					tpmKey = fmt.Sprintf("tpm:admin:%d", id)
				}
			}
		}

		// Use token estimation if available, fallback to default reservation
		reservation := estimateTokens(c)
		if reservation <= 0 || reservation < defaultReservation {
			reservation = defaultReservation
		}

		ctx := c.Request.Context()
		windowTTL := tpmWindowTTLSeconds

		// Key-level TPM: atomic reserve. With no global TPM and none on the
		// key there is no key-level counter to reserve against — and that
		// used to end this middleware here, so a team's and an organization's
		// own TPM limits were never checked under the default configuration
		// (rate_limit.tpm = 0). RPM reads a global 0 as switching off the
		// global counter alone; TPM now does too.
		if limit > 0 {
			result, err := reserveTPMAtomicScript.Run(ctx, rdb, []string{tpmKey}, reservation, limit, windowTTL).Int64Slice()
			if err != nil {
				if failClosed {
					writeGatewayError(c, http.StatusServiceUnavailable, "server_error", "rate limiter unavailable")
					return
				}
				c.Set("tpm_key", tpmKey)
				c.Set("tpm_reservations", res)
				c.Next()
				return
			}
			if len(result) > 1 && result[1] == 0 {
				abortTPMLimit(c, rdb, tpmKey, limit, "token rate limit exceeded")
				return
			}
			// Set X-RateLimit headers for successful key-level check
			if len(result) > 0 {
				setRateLimitHeaders(c, limit, limit-int(result[0]), rdb, tpmKey)
			}
			res.Key = reservation
		}

		// Team-level TPM limiting (API key or JWT admin routes)
		teamID := resolveTeamID(c, apiKey)
		if teamID > 0 {
			team := teamCache.Get(ctx, teamID)
			if team != nil && team.TPMLimit > 0 {
				teamTPMKey := fmt.Sprintf("tpm:team:%d", team.ID)
				teamResult, teamErr := reserveTPMAtomicScript.Run(ctx, rdb, []string{teamTPMKey}, reservation, team.TPMLimit, windowTTL).Int64Slice()
				if teamErr == nil && len(teamResult) > 1 && teamResult[1] == 0 {
					// Team rejected: refund key-level reservation via the
					// negative-delta-safe script — a bare DECRBY can resurrect
					// an expired key as a negative counter with no TTL, gifting
					// free headroom for the rest of the new window.
					if res.Key > 0 {
						refundTPMReservation(ctx, rdb, tpmKey, reservation)
						res.Key = 0
					}
					abortTPMLimit(c, rdb, teamTPMKey, team.TPMLimit, "team token rate limit exceeded")
					return
				}
				if teamErr == nil {
					res.Team = reservation
				}
			}
		}

		// Org-level TPM limiting
		if orgCache != nil {
			if orgID := c.GetInt64("org_id"); orgID != 0 {
				org := orgCache.Get(ctx, orgID)
				if org != nil && org.TPMLimit > 0 {
					orgTPMKey := fmt.Sprintf("tpm:org:%d", org.ID)
					orgResult, orgErr := reserveTPMAtomicScript.Run(ctx, rdb, []string{orgTPMKey}, reservation, org.TPMLimit, windowTTL).Int64Slice()
					if orgErr == nil && len(orgResult) > 1 && orgResult[1] == 0 {
						// Org rejected: refund key and team reservations (same
						// negative-delta-safe script rationale as above).
						if res.Key > 0 {
							refundTPMReservation(ctx, rdb, tpmKey, reservation)
							res.Key = 0
						}
						if res.Team > 0 && teamID > 0 {
							teamTPMKey := fmt.Sprintf("tpm:team:%d", teamID)
							refundTPMReservation(ctx, rdb, teamTPMKey, reservation)
							res.Team = 0
						}
						abortTPMLimit(c, rdb, orgTPMKey, org.TPMLimit, "organization token rate limit exceeded")
						return
					}
					if orgErr == nil {
						res.Org = reservation
					}
				}
			}
		}

		c.Set("tpm_key", tpmKey)
		c.Set("tpm_reservations", res)
		c.Next()
	}
}

func ReportTokens(rdb *redis.Client, orgCache *OrgCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Deferred so the reconciliation also runs when a handler panics —
		// otherwise the TPM reservation leaks until its TTL expires.
		defer func() {
			tpmKey, exists := c.Get("tpm_key")
			if !exists {
				return
			}
			key := tpmKey.(string)

			inputTokens, _ := c.Get("input_tokens")
			outputTokens, _ := c.Get("output_tokens")
			total := 0
			if v, ok := inputTokens.(int); ok {
				total += v
			}
			if v, ok := outputTokens.(int); ok {
				total += v
			}

			// Extract per-level reservations for delta adjustment
			var keyRes, teamRes, orgRes int
			if resVal, ok := c.Get("tpm_reservations"); ok {
				if res, ok := resVal.(*tpmReservations); ok {
					keyRes = res.Key
					teamRes = res.Team
					orgRes = res.Org
				}
			}

			// No usage published (failed/rejected/idempotent-replay request):
			// refund the reservations instead of leaking them until the window
			// TTL expires — the deltas below become (0 - reserved).
			if total <= 0 && keyRes == 0 && teamRes == 0 && orgRes == 0 {
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// Key level: adjust from reservation to actual usage
			if key != "" {
				if delta := total - keyRes; delta != 0 {
					RecordTPMSettlementCorrection(delta)
					if _, err := incrByExpireScript.Run(ctx, rdb, []string{key}, delta, tpmWindowTTLSeconds).Result(); err != nil {
						slog.Warn("report tokens redis atomic incrby failed", "key", key, "error", err)
					}
				}
			}

			// Also report to team TPM counter if applicable
			apiKey := GetAPIKeyFromContext(c)
			teamID := resolveTeamID(c, apiKey)
			if teamID > 0 && (total > 0 || teamRes > 0) {
				teamTPMKey := fmt.Sprintf("tpm:team:%d", teamID)
				if delta := total - teamRes; delta != 0 {
					if _, err := incrByExpireScript.Run(ctx, rdb, []string{teamTPMKey}, delta, tpmWindowTTLSeconds).Result(); err != nil {
						slog.Warn("report tokens redis team atomic incrby failed", "key", teamTPMKey, "error", err)
					}
				}
			}

			// Report to org TPM counter
			if orgCache != nil {
				if orgID := c.GetInt64("org_id"); orgID != 0 && (total > 0 || orgRes > 0) {
					orgTPMKey := fmt.Sprintf("tpm:org:%d", orgID)
					if delta := total - orgRes; delta != 0 {
						if _, err := incrByExpireScript.Run(ctx, rdb, []string{orgTPMKey}, delta, tpmWindowTTLSeconds).Result(); err != nil {
							slog.Warn("report tokens redis org atomic incrby failed", "key", orgTPMKey, "error", err)
						}
					}
				}
			}
		}()
		c.Next()
	}
}

// --- Internal helpers ---

func isRateLimited(ctx context.Context, rdb *redis.Client, key string, rpm int) bool {
	count, err := incrExpireScript.Run(ctx, rdb, []string{key}, int(time.Minute.Seconds())).Int64()
	if err != nil {
		return false
	}
	return count > int64(rpm)
}

// isRateLimitedWithHeaders checks RPM limit and sets X-RateLimit headers.
// Returns true if rate limited (and aborts the request).
func isRateLimitedWithHeaders(c *gin.Context, rdb *redis.Client, key string, rpm int) bool {
	count, err := incrExpireScript.Run(c.Request.Context(), rdb, []string{key}, int(time.Minute.Seconds())).Int64()
	if err != nil {
		// Redis error: fail-open, no headers
		return false
	}
	if count > int64(rpm) {
		retryAfter := retryAfterFromTTL(c.Request.Context(), rdb, key)
		c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))
		c.Header("X-RateLimit-Reset", rateLimitReset(retryAfter))
		c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", rpm))
		c.Header("X-RateLimit-Remaining", "0")
		writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded")
		return true
	}
	remaining := int64(rpm) - count
	if remaining < 0 {
		remaining = 0
	}
	c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", rpm))
	c.Header("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
	return false
}

// keyThrottleKey is the throttle key handed to the script for a key with an
// RPM limit of its own: the key's own while throttling is on, a name that
// never exists while it is off — switching throttling off takes effect at
// once, whatever throttle keys are still to expire.
func keyThrottleKey(keyID int64) string {
	if !loopthrottle.Enabled() {
		return "loopthrottle:off"
	}
	return loopthrottle.Key(keyID)
}

// isKeyRateLimitedWithHeaders is the key-level RPM check with the loop
// throttle folded into the same Lua call (no extra Redis round trip): when
// the commercial loop scanner flagged this key, the effective limit is the
// lower of the configured RPM and the throttled RPM, and a rejection is
// reported as loop_throttled with the throttle window's remaining seconds.
// rpm 0 is a key with no RPM limit of its own — then only the throttle binds,
// and without one the call is the same as no check at all.
func isKeyRateLimitedWithHeaders(c *gin.Context, rdb *redis.Client, rpmKey, throttleKey string, rpm int) bool {
	res, err := keyRPMThrottleScript.Run(c.Request.Context(), rdb, []string{rpmKey, throttleKey}, int(time.Minute.Seconds()), rpm).Int64Slice()
	if err != nil || len(res) < 3 {
		// Redis error: fail-open, no headers
		return false
	}
	count, limit, throttleTTL := res[0], res[1], res[2]
	if limit <= 0 {
		return false
	}
	if count > limit {
		retryAfter := retryAfterFromTTL(c.Request.Context(), rdb, rpmKey)
		if throttleTTL > 0 {
			retryAfter = int(throttleTTL) + 1
		}
		c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))
		c.Header("X-RateLimit-Reset", rateLimitReset(retryAfter))
		c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", limit))
		c.Header("X-RateLimit-Remaining", "0")
		if throttleTTL > 0 {
			// Pinned for the ledger: without it the row reads rate_limit,
			// the same as an ordinary key RPM limit.
			c.Set("error_type", "loop_throttled")
			writeGatewayError(c, http.StatusTooManyRequests, "loop_throttled",
				"this key is temporarily rate limited because of short-interval repeated requests")
			return true
		}
		writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded")
		return true
	}
	remaining := limit - count
	if remaining < 0 {
		remaining = 0
	}
	c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", limit))
	c.Header("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
	return false
}

// retryAfterFromTTL returns the remaining seconds until the rate limit window resets.
// Falls back to 60 seconds if TTL lookup fails.
func retryAfterFromTTL(ctx context.Context, rdb *redis.Client, key string) int {
	ttl, err := rdb.TTL(ctx, key).Result()
	if err != nil || ttl <= 0 {
		return 60
	}
	return int(ttl.Seconds()) + 1
}

// setRateLimitHeaders sets X-RateLimit headers for a successful TPM check.
func setRateLimitHeaders(c *gin.Context, limit, remaining int, rdb *redis.Client, key string) {
	if remaining < 0 {
		remaining = 0
	}
	c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", limit))
	c.Header("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
}

// rateLimitReset is X-RateLimit-Reset: the moment the window that refused the
// request starts over, as a Unix timestamp in seconds — Retry-After's own
// figure, read off the clock. The header was documented and never sent.
func rateLimitReset(retryAfter int) string {
	return fmt.Sprintf("%d", time.Now().Add(time.Duration(retryAfter)*time.Second).Unix())
}

func abortRateLimit(c *gin.Context) {
	c.Header("Retry-After", "60")
	c.Header("X-RateLimit-Reset", rateLimitReset(60))
	writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded")
}

// abortTPMLimit aborts with a 429 TPM error, using dynamic Retry-After from Redis TTL.
func abortTPMLimit(c *gin.Context, rdb *redis.Client, key string, limit int, message string) {
	retryAfter := retryAfterFromTTL(c.Request.Context(), rdb, key)
	c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))
	c.Header("X-RateLimit-Reset", rateLimitReset(retryAfter))
	c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", limit))
	c.Header("X-RateLimit-Remaining", "0")
	writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", message)
}

// resolveTeamID returns the team ID from API key context or JWT admin context.
func resolveTeamID(c *gin.Context, apiKey *model.APIKey) int64 {
	if apiKey != nil && apiKey.TeamID != nil {
		return *apiKey.TeamID
	}
	if tid, exists := c.Get("team_id"); exists {
		if id, ok := tid.(int64); ok {
			return id
		}
	}
	return 0
}
