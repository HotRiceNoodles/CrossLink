package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/translator"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

const maxContentLen = 65536

func truncateContent(s string) string {
	if utf8.RuneCountInString(s) <= maxContentLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxContentLen])
}

type AnthropicHandler struct {
	svc          *service.GatewayService
	resolver     *router.Resolver
	usageSvc     *service.UsageService
	idemCache    *service.IdempotencyCache
	guardrailSvc *guardrail.GuardrailService
	budgetSvc    *service.BudgetService      // pre-request budget reservation (C5); nil = disabled
	calibration  *service.CalibrationService // context analysis calibration; nil = disabled (Task 9 wires it)
	toolObs      domain.ToolObserver         // agent toolset profiling seam (Pro overlay); nil = disabled
}

func NewAnthropicHandler(svc *service.GatewayService, resolver *router.Resolver, usageSvc *service.UsageService, idemCache *service.IdempotencyCache, guardrailSvc *guardrail.GuardrailService) *AnthropicHandler {
	return &AnthropicHandler{svc: svc, resolver: resolver, usageSvc: usageSvc, idemCache: idemCache, guardrailSvc: guardrailSvc}
}

// SetBudgetSvc injects the budget service used for pre-request budget
// reservation (concurrency-safe enforcement, C5). Optional; nil disables it.
func (h *AnthropicHandler) SetBudgetSvc(b *service.BudgetService) { h.budgetSvc = b }

// idemBodyFingerprint binds an idempotency entry to the exact request body
// (Phase-1 checklist §6.2: same key + different body = definite conflict).
func idemBodyFingerprint(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// idemEffortTargetAuthorized re-verifies the CURRENT policy for an
// effort-carrying replay (checklist §6.2): entries written with a binding
// re-authorize their exact provider/model ("A revoked, B still compatible"
// must still refuse); legacy entries without binding fall back to the
// conservative full re-check — any currently eligible candidate.
func (h *AnthropicHandler) idemEffortTargetAuthorized(c *gin.Context, req *domain.AnthropicRequest, orgID int64, cached *service.CachedResponse) bool {
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil {
		return false
	}
	expanded := service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	if len(expanded) == 0 {
		expanded = routes
	}
	eligible, _ := service.FilterEffortEligibleRoutes(expanded, req.Extensions)
	if cached.ExecProvider != "" {
		for _, r := range eligible {
			if r.Provider != nil && r.Provider.Name() == cached.ExecProvider && r.ProviderModel == cached.ExecModel {
				return true
			}
		}
		return false
	}
	return len(eligible) > 0
}

// SetCalibration injects the token-estimation calibration service
// (context analysis). Optional; nil disables calibration.
func (h *AnthropicHandler) SetCalibration(c *service.CalibrationService) { h.calibration = c }

// SetToolObserver injects the agent toolset profiling observer (commercial
// overlay seam). Optional; nil (Community) disables observation entirely.
func (h *AnthropicHandler) SetToolObserver(o domain.ToolObserver) { h.toolObs = o }

// estimateAnthropicInputTokens rough-estimates the input token count of an
// Anthropic /v1/messages request, for pre-request budget reservation (C5).
func estimateAnthropicInputTokens(req *domain.AnthropicRequest) int {
	if req == nil {
		return 0
	}
	n := 0
	for _, msg := range req.Messages {
		n += token.Estimate(translator.ExtractContentText(msg.Content))
	}
	if len(req.System) > 0 {
		n += token.Estimate(string(req.System))
	}
	return n
}

func (h *AnthropicHandler) logFailure(c *gin.Context, model string, statusCode int, start time.Time, gatewayErr error, sessionID string) {
	var keyID int64
	var teamID int64
	orgID := c.GetInt64("org_id")
	templateID := readTemplateID(c)
	priceMult := readPriceMultiplier(c)
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		keyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	var providerID, accountID, overflowFromProviderID int64
	var affinityHit, planOverflow bool
	var routeErr *service.RouteError
	if errors.As(gatewayErr, &routeErr) && routeErr.Route != nil {
		providerID = routeErr.Route.ProviderRow.ID
		accountID, affinityHit = routeErr.Route.AccountID, routeErr.Route.AffinityHit
		planOverflow = routeErr.PlanOverflow
		overflowFromProviderID = routeErr.PlanOverflowFromProviderID
	}
	var fallbackCount int
	var retryCount int
	if routeErr != nil {
		fallbackCount = routeErr.FallbackCount
		retryCount = routeErr.RetryCount
	}
	// Error observability L1/L1.5: sanitized upstream message, status/type/
	// code/param and the failure stage. L2: per-provider attempt timeline
	// when the error came from routing.
	det := errorInfo(gatewayErr)
	var attempts datatypes.JSON
	if routeErr != nil {
		attempts = attemptsJSON(routeErr.Attempts)
	}
	c.Set("usage_logged", true)
	submitAttributedUsage(h.usageSvc, c, &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "anthropic",
		ModelRequested:             model,
		ProviderID:                 providerID,
		ProviderAccountID:          accountID,
		PlanOverflow:               planOverflow,
		PlanOverflowFromProviderID: overflowFromProviderID,
		AffinityHit:                affinityHit,
		APIKeyID:                   keyID,
		TeamID:                     teamID,
		OrgID:                      orgID,
		StatusCode:                 statusCode,
		ErrorType:                  failureErrorType(gatewayErr),
		ErrorMessage:               det.Message,
		UpstreamStatus:             det.UpstreamStatus,
		UpstreamErrorCode:          det.Code,
		UpstreamErrorType:          det.Type,
		UpstreamErrorParam:         det.Param,
		ErrorStage:                 det.Stage,
		Attempts:                   attempts,
		LatencyMs:                  time.Since(start).Milliseconds(),
		FallbackCount:              fallbackCount,
		RetryCount:                 retryCount,
		TemplateID:                 templateID,
		PriceMultiplier:            priceMult,
	}, nil)
}

func extractLastUserMessage(messages []domain.AnthropicMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return translator.ExtractContentText(messages[i].Content)
		}
	}
	return ""
}

func (h *AnthropicHandler) HandleMessages(c *gin.Context) {
	var req domain.AnthropicRequest
	var bodyBytes []byte
	if cached := middleware.GetBodyBytes(c); cached != nil {
		bodyBytes = cached
	} else {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(c.Request.Body, 10<<20))
		if err != nil {
			logRequestStageError(h.usageSvc, c, "anthropic", "", http.StatusBadRequest, "invalid_request_error", "request", err.Error())
			c.JSON(http.StatusBadRequest, gin.H{"type": "error", "error": gin.H{"type": "invalid_request_error", "message": "request too large"}})
			c.Abort()
			return
		}
		c.Request.Body.Close()
		c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusBadRequest, "invalid_request_error", "request", err.Error())
		c.JSON(http.StatusBadRequest, gin.H{
			"type":  "error",
			"error": gin.H{"type": "invalid_request_error", "message": safeProviderError(err)},
		})
		return
	}

	// M3 admission (design §1/§2): the pre-cache middleware owns the verdict
	// in production — reuse its envelope from the context; the local fallback
	// covers direct handler invocations (tests) where the middleware chain
	// did not run.
	if v, ok := c.Get(middleware.AdmissionEnvelopeKey); ok {
		if env, valid := v.(*domain.ProtocolExtensions); valid {
			req.Extensions = env
		}
	} else if ext, aerr := admission.Admit("anthropic", bodyBytes, c.GetHeader("anthropic-beta")); aerr != nil {
		middleware.NoteRefused(c, "anthropic", aerr)
		logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusBadRequest, "invalid_request_error", "request", aerr.Error())
		c.JSON(http.StatusBadRequest, gin.H{
			"type":  "error",
			"error": gin.H{"type": "invalid_request_error", "message": aerr.Error()},
		})
		return
	} else if ext != nil {
		req.Extensions = ext
		// Publish it where the middleware would have, so the error path can
		// tell which unmodeled fields this request carried.
		c.Set(middleware.AdmissionEnvelopeKey, ext)
	}

	start := time.Now()
	sessionID := c.GetHeader("X-Session-ID")

	c.Set("model", req.Model)
	c.Set("stream", req.Stream)

	// A request with no model in it is a request mistake. It used to travel as
	// far as the resolver — which has no mapping for "" — and come back as a
	// 500 api_error: an SDK retries those.
	if req.Model == "" {
		logRequestStageError(h.usageSvc, c, "anthropic", "", http.StatusBadRequest, "invalid_request_error", "request", anthropicMissingModelMessage)
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", anthropicMissingModelMessage)
		return
	}

	// Modality guard: a capability alias must match this endpoint's modality.
	orgID := c.GetInt64("org_id")
	templateID := readTemplateID(c)
	priceMult := readPriceMultiplier(c)
	if !guardCapabilityModality(c, h.resolver, h.usageSvc, "anthropic", req.Model, domain.ModalityText, rejectModalityAnthropic) {
		return
	}

	// KV-cache affinity (plan pools): the key rides the request context into
	// GatewayService's Resolve, which is what prefers the bound account.
	withAffinityKey(c, affinityKeyAnthropic(c, &req))
	// A pricing rule's context tier is chosen at routing on this estimate and
	// re-checked at settlement with the tokens the upstream reports.
	c.Request = c.Request.WithContext(pricing.WithInputEstimate(c.Request.Context(), estimateAnthropicInputTokens(&req)))

	// C5/M5: concurrency-safe budget reservation against the CEILING price of
	// the expanded fallback chain (cheapest-primary failover to a pricier
	// fallback must not spend past the reservation). The Anthropic path
	// delegates routing to GatewayService, so resolve here solely for the
	// estimate (resolver is cache-backed, cheap). A chain that starts in a
	// plan pool defers its reservation to the overflow gate instead.
	var maxCtx *int // primary route's context window, captured synchronously (analysis input)
	if routes, rerr := h.resolver.Resolve(c.Request.Context(), req.Model, orgID); rerr == nil && len(routes) > 0 {
		// Routing trace (000141): captured synchronously here, before any
		// goroutine — gin.Context dies with the request.
		noteRoutingDecision(c, routes)
		maxCtx = routes[0].MaxContext
		expanded := service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
		if len(expanded) == 0 {
			expanded = routes
		}
		// P3 modality gate (design §5.2): messages serves ""|"text" only.
		// GatewayService re-applies the gate on its own resolve (double-gate,
		// same pattern as effort eligibility); this early gate keeps the
		// budget reservation from holding against incompatible candidates.
		if gated, gerr := service.GateRoutesForText(expanded); gerr != nil {
			logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusBadRequest, "invalid_request_error", "resolve", gerr.Error())
			c.JSON(http.StatusBadRequest, gin.H{
				"type":  "error",
				"error": gin.H{"type": "invalid_request_error", "message": gerr.Error()},
			})
			return
		} else {
			expanded = gated
		}
		// output_config eligibility (checklist §6.1): the routes that can
		// carry the field come first, BEFORE the reservation, so a candidate
		// that cannot does not inflate the ceiling into a spurious 429.
		// GatewayService applies the same filter to the same expanded chain
		// before the engine (identical inputs via the cache-backed resolver),
		// so reserve set == execution set. A chain with no such route is left
		// as configured — the request still goes out.
		expanded, _ = service.FilterEffortEligibleRoutes(expanded, req.Extensions)
		if !reserveBudgetPlanAware(c, h.budgetSvc, estimateAnthropicInputTokens(&req), req.MaxTokens, expanded) {
			return
		}
	}

	// Idempotency cache check (non-stream only)
	if !req.Stream {
		if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
			var idemKeyID int64
			if key := middleware.GetAPIKeyFromContext(c); key != nil {
				idemKeyID = key.ID
			}
			// Phase-1 replay binding (checklist §6.2): the shared key space is
			// endpoint-scoped and body-fingerprinted; a mismatch is a definite
			// conflict — reply, never re-execute.
			idemFingerprint := idemBodyFingerprint(bodyBytes)
			cached, verdict, conflictReason := h.idemCache.GetVerified(c.Request.Context(), idemKeyID, idemKey, "/v1/messages", idemFingerprint)
			if verdict == service.IdemConflict {
				c.Set("skip_call_count", true) // zero upstream calls, zero new charges
				logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusConflict, "idempotency_conflict", "request", conflictReason)
				c.JSON(http.StatusConflict, gin.H{
					"type":  "error",
					"error": gin.H{"type": "idempotency_conflict", "message": conflictReason},
				})
				return
			}
			if verdict == service.IdemOK {
				// Re-check the replayed body against the CURRENT response
				// policy — a cached response must never bypass updated rules. A
				// policy rejection REPLIES with an error: an idempotent replay
				// must never re-execute the (possibly side-effecting) operation.
				// The replay request itself carries the original user input —
				// pass it so context-aware engines review the cached output as
				// a (prompt, response) pair instead of a degraded promptless
				// check (same turn semantics as the non-cached path).
				if !idemReplayPassesGuardrail(c, h.guardrailSvc, cached.Body, req.Model, extractLastUserMessage(req.Messages)) {
					c.Set("skip_call_count", true) // rejected before any upstream work
					c.JSON(http.StatusBadRequest, gin.H{"type": "error", "error": gin.H{"type": "guardrail_blocked", "message": "blocked by guardrail"}})
					return
				}
				// Effort replay authorization (checklist §6.2): verify the
				// CURRENT policy of the ORIGINAL execution target. Bounded
				// entries re-authorize their exact provider/model; legacy
				// entries (pre-binding) fall back to the conservative full
				// re-check — ANY currently eligible candidate.
				if service.RequestCarriesEffort(req.Extensions) && !h.idemEffortTargetAuthorized(c, &req, orgID, cached) {
					c.Set("skip_call_count", true) // zero upstream calls, zero new charges
					msg := "idempotency replay refused: the route that produced this result no longer accepts output_config"
					logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusConflict, "idempotency_conflict", "request", msg)
					c.JSON(http.StatusConflict, gin.H{
						"type":  "error",
						"error": gin.H{"type": "idempotency_conflict", "message": msg},
					})
					return
				}
				c.Set("skip_call_count", true) // idempotent replay: no new upstream work
				safeHeaders := map[string]bool{"Content-Type": true, "X-Request-Id": true, "X-RateLimit-Limit": true, "X-RateLimit-Remaining": true, "X-RateLimit-Reset": true}
				for k, v := range cached.Headers {
					if safeHeaders[k] {
						c.Header(k, v)
					}
				}
				c.Data(cached.StatusCode, "application/json", cached.Body)
				return
			}
			// Concurrent-duplicate guard: claim the key so a second request with
			// the same key cannot also execute while this one is in flight.
			releaseIdem, acquired := h.idemCache.TryAcquire(c.Request.Context(), idemKeyID, idemKey)
			if !acquired {
				c.Set("skip_call_count", true) // rejected before any upstream work
				c.JSON(http.StatusConflict, gin.H{
					"type":  "error",
					"error": gin.H{"type": "invalid_request_error", "message": "idempotency key is currently in use by another request"},
				})
				c.Abort()
				return
			}
			defer releaseIdem()
		}
	}

	if req.Stream {
		h.handleStream(c, &req, maxCtx, start, sessionID)
		return
	}

	result, err := h.svc.Chat(c.Request.Context(), &req, sessionID, orgID)
	if err != nil {
		if errors.Is(err, service.ErrModalityMismatch) {
			// P3 race path: mapping reclassified between the handler pre-check
			// and the gateway's resolve — same stable 400.
			logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusBadRequest, "invalid_request_error", "resolve", service.ErrModalityMismatch.Error())
			c.JSON(http.StatusBadRequest, gin.H{
				"type":  "error",
				"error": gin.H{"type": "invalid_request_error", "message": service.ErrModalityMismatch.Error()},
			})
			return
		}
		h.logFailure(c, req.Model, gatewayErrorStatus(err), start, err, sessionID)
		h.writeError(c, err, req.Model)
		return
	}

	respBody, err := json.Marshal(result.Response)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": "marshal failed"}})
		return
	}

	// Extract identity for guardrail and usage logging
	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}

	// Response-side guardrail check
	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() {
		// Join checkable fragments (text, thinking, tool_use input) with
		// per-block offsets so span masks can be applied in place.
		var joined strings.Builder
		type blockRange struct{ start, end int }
		ranges := make([]blockRange, len(result.Response.Content))
		for bi := range result.Response.Content {
			block := &result.Response.Content[bi]
			var frag string
			switch block.Type {
			case "text":
				frag = block.Text
			case "thinking":
				// A thinking block keys its text as "thinking", not "text".
				frag = block.Thinking
			case "tool_use":
				if len(block.Input) > 0 {
					// Canonical form: JSON escapes decoded for detection
					// (the tool decodes them when parsing input).
					frag = canonicalArgsJSON(string(block.Input))
				}
			}
			if frag == "" {
				continue
			}
			if joined.Len() > 0 {
				joined.WriteString("\n")
			}
			ranges[bi].start = joined.Len()
			joined.WriteString(frag)
			ranges[bi].end = joined.Len()
		}
		respText := joined.String()
		if respText != "" {
			grCtx, grCancel := responseCheckCtx(c, h.guardrailSvc)
			defer grCancel()
			grResult, grErr := h.guardrailSvc.Check(grCtx, &guardrail.CheckRequest{
				Content:   respText,
				Direction: guardrail.DirectionResponse,
				Model:     req.Model,
				APIKeyID:  apiKeyID,
				TeamID:    teamID,
				OrgID:     orgID,
				Prompt:    extractLastUserMessage(req.Messages),
			})
			if grErr != nil {
				if h.guardrailSvc.IsFailOpen() {
					slog.Warn("guardrail: response check failed, fail-open", "error", grErr)
				} else {
					slog.Error("guardrail: response check failed", "error", grErr)
					h.refuseNonStream(c, &req, result, start, sessionID, guardrailUnavailable())
					return
				}
			}
			// Partial coverage is observable on every non-stream path: the
			// checked output exceeded the inspection limit and only its
			// prefix was scanned (usage_logs / security events pick this up).
			if grResult != nil && grResult.Truncated {
				c.Set("guardrail_truncated", true)
			}
			if grErr == nil && grResult != nil && grResult.Blocked {
				if grResult.Action == "block" {
					h.refuseNonStream(c, &req, result, start, sessionID, blockedByGuardrail(grResult.RuleName))
					return
				}
				if grResult.Action == "review" {
					// 拦截待人工复核：不放行内容；复核结论仅关闭审计闭环。
					h.refuseNonStream(c, &req, result, start, sessionID, pendingGuardrailReview(grResult.RuleName))
					return
				}
				if grResult.Action == "log" {
					c.Set("guardrail_triggered", true)
					c.Set("guardrail_rule", grResult.RuleName)
				}
			} else if grResult != nil && grResult.Action == "mask" {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grResult.RuleName)
				if len(grResult.MaskedSpans) > 0 {
					// In-place per-block masking preserves structure.
					for bi := range result.Response.Content {
						r := ranges[bi]
						if r.end <= r.start {
							continue
						}
						masked := maskJoinedRange(respText, grResult.MaskedSpans, r.start, r.end)
						if masked == nil {
							continue
						}
						block := &result.Response.Content[bi]
						switch block.Type {
						case "text":
							block.Text = *masked
						case "thinking":
							// Mask the field the block actually carries (same in-place
							// rule as the stream guardrail); writing "text" here left the
							// reasoning unmasked and added a stray text field.
							block.Thinking = *masked
						case "tool_use":
							if !json.Valid([]byte(*masked)) {
								// Masked tool input is no longer valid JSON —
								// refuse to emit unmasked input.
								h.refuseNonStream(c, &req, result, start, sessionID, blockedByGuardrail(grResult.RuleName))
								return
							}
							block.Input = json.RawMessage(*masked)
						}
					}
					respBody, _ = json.Marshal(result.Response)
				} else if grResult.MaskedContent != "" {
					// Legacy whole-string mask cannot be mapped back to blocks
					// without collapsing structure (and leaving tool_use input
					// unmasked). Refuse to emit: controlled rejection.
					slog.Warn("guardrail: response mask without spans cannot be applied field-safely, blocking", "rule", grResult.RuleName)
					h.refuseNonStream(c, &req, result, start, sessionID, blockedByGuardrail(grResult.RuleName))
					return
				}
			} else if grResult != nil && grResult.Action == "log" {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grResult.RuleName)
			}
		}
	}
	setFallbackHeaders(c, result.ModelUsed, result.FallbackCount)
	// Kept for a replay before the answer is written, not after: between the
	// two the process could go down with the answer delivered and nothing
	// remembered of it, and the client's retry of the same key ran the
	// request — and paid for it — a second time.
	if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
		// Phase-1 binding (checklist §6.2): endpoint + request fingerprint +
		// the actual execution target, so a later replay re-authorizes THIS
		// provider/model against the current policy.
		_ = h.idemCache.SetWithBinding(c.Request.Context(), apiKeyID, idemKey, &service.CachedResponse{
			StatusCode: http.StatusOK,
			Body:       respBody,
		}, service.IdemBinding{
			Endpoint:     "/v1/messages",
			Fingerprint:  idemBodyFingerprint(bodyBytes),
			ExecProvider: result.ProviderName,
			ExecModel:    result.ModelUsed,
		})
	}
	c.Header("Content-Type", "application/json")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(respBody) // the client is gone if this fails; usage is still settled below

	// Cache-aware cost so the usage row and ReportBudgetUsage agree (the budget
	// middleware prefers the precomputed "cost" context value). The 1-hour
	// share of the cache writes takes its own write premium.
	cc := publishNonStreamUsage(c, result)
	c.Set("usage_logged", true)

	entry := &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "anthropic",
		ModelRequested:             req.Model,
		ModelUsed:                  result.ModelUsed,
		ProviderID:                 result.ProviderID,
		TokensEstimated:            result.UsageEstimated,
		ProviderAccountID:          result.ProviderAccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                result.AffinityHit,
		APIKeyID:                   apiKeyID,
		TeamID:                     teamID,
		OrgID:                      orgID,
		InputTokens:                result.InputTokens,
		OutputTokens:               result.OutputTokens,
		InputPrice:                 result.InputPrice,
		OutputPrice:                result.OutputPrice,
		PricingDetail:              datatypes.JSON(result.PricingDetail),
		LatencyMs:                  result.LatencyMs,
		StatusCode:                 http.StatusOK,
		// M0: strips audit rides the attempts timeline even on success.
		Attempts:        attemptsJSON(result.Attempts),
		FallbackCount:   result.FallbackCount,
		RetryCount:      result.RetryCount,
		ReasoningTokens: result.ReasoningTokens,
		CacheReadTokens: result.CacheReadTokens,
		// 断点 A 修复(非流+流式):成本已按写入 1.25× 计(result.CachePricing，默认即 Anthropic 价目表),
		// 列此前唯独不落——usage_logs.cache_creation_tokens 在 Anthropic 方向恒 0。
		CacheCreationTokens:      result.CacheCreationTokens,
		CacheCreation1hTokens:    result.CacheCreation1hTokens,
		EngineCacheCreatedTokens: result.EngineCacheCreatedTokens,
		SessionID:                sessionID,
		TemplateID:               templateID,
		PriceMultiplier:          priceMult,
		PrecomputedCost:          cc.Cost,
		CacheDiscount:            &cc.Discount,
		PricingInputs:            service.TokenPricingInputs(result.CachePricing, 1),
	}
	submitAttributedUsage(h.usageSvc, c, entry, func() {
		if v, ok := c.Get("guardrail_triggered"); ok {
			if b, _ := v.(bool); b {
				entry.GuardrailTriggered = true
			}
		}
		if v, ok := c.Get("guardrail_rule"); ok {
			if s, _ := v.(string); s != "" {
				entry.GuardrailRule = s
			}
		}
		if v, ok := c.Get("guardrail_truncated"); ok {
			if b, _ := v.(bool); b {
				entry.GuardrailTruncated = true
			}
		}
		if v, ok := c.Get("agent_type"); ok {
			if s, _ := v.(string); s != "" {
				entry.AgentType = s
			}
		}
		if v, ok := c.Get("security_events"); ok {
			if d, _ := v.(datatypes.JSON); d != nil {
				entry.SecurityEvents = d
			}
		}
		if v, ok := c.Get("cache_hit"); ok {
			if b, _ := v.(bool); b {
				entry.CacheHit = true
			}
		}
		if h.usageSvc.IsContentLogEnabled() {
			entry.UserMessage = truncateContent(extractLastUserMessage(req.Messages))
			var texts []string
			for _, block := range result.Response.Content {
				if block.Type == "text" {
					texts = append(texts, block.Text)
				}
			}
			if len(texts) > 0 {
				entry.ModelResponse = truncateContent(strings.Join(texts, "\n"))
			}
		}
		observeTools(h.toolObs, buildAnthropicToolObservation(toolsetInput{
			keyID:    apiKeyID,
			teamID:   teamID,
			orgID:    orgID,
			model:    result.ModelUsed,
			cacheHit: entry.CacheHit,
		}, &req, result.Response))
		BuildContextAnalysisResult(contextAnalysisInput{
			anthropicReq:   &req,
			maxContext:     maxCtx,
			maxTokens:      req.MaxTokens,
			modelUsed:      result.ModelUsed,
			observeFn:      calibrationObserveOf(h.calibration),
			factorFn:       calibrationFactorOf(h.calibration),
			inputFromUpstr: result.UsageFromUpstr,
			inputTokens:    result.InputTokens,
		}).apply(entry)
	})
}

func (h *AnthropicHandler) handleStream(c *gin.Context, req *domain.AnthropicRequest, maxCtx *int, start time.Time, sessionID string) {
	// Streaming responses are not replay-cached; the idempotency key is only
	// used to prevent concurrent duplicate execution.
	if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
		var idemKeyID int64
		if key := middleware.GetAPIKeyFromContext(c); key != nil {
			idemKeyID = key.ID
		}
		releaseIdem, acquired := h.idemCache.TryAcquire(c.Request.Context(), idemKeyID, idemKey)
		if !acquired {
			c.Set("skip_call_count", true) // rejected before any upstream work
			c.JSON(http.StatusConflict, gin.H{
				"type":  "error",
				"error": gin.H{"type": "invalid_request_error", "message": "idempotency key is currently in use by another request"},
			})
			c.Abort()
			return
		}
		defer releaseIdem()
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		slog.Error("response writer does not support flushing")
		c.JSON(http.StatusInternalServerError, gin.H{
			"type":  "error",
			"error": gin.H{"type": "api_error", "message": "streaming not supported"},
		})
		return
	}

	// The stream's status and headers are not set here but once the upstream
	// has taken the request (startAnthropicStream below): a failure before
	// that moment is still free to answer with a real status code.

	var modelRespBuf strings.Builder
	var streamToolNames []string // tool names seen in tool_use block starts (toolset profiling)
	var firstTokenAt time.Time
	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	orgID := c.GetInt64("org_id")
	templateID := readTemplateID(c)
	priceMult := readPriceMultiplier(c)

	var grWrapper *guardrail.CallbackStreamGuardrail
	var messageStopSent bool
	// How the stream ended, for usage_logs.stream_end: the output guardrail
	// ended it, or the client left (a write to it failed, or the request was
	// cancelled). messageStopSent alone cannot tell a complete stream from a
	// cut one — the cut one is closed out with a message_stop as well.
	var guardrailStopped, clientGone bool
	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() && h.guardrailSvc.StreamModeFor(c.Request.Context()) != "incremental" {
		grWrapper = guardrail.NewCallbackStreamGuardrail(h.guardrailSvc, req.Model, apiKeyID, teamID, orgID, c.Request.Context())
		grWrapper.SetTurnPrompt(extractLastUserMessage(req.Messages))
	}
	strictMode := grWrapper != nil && grWrapper.Strict()
	var strictOverflow bool

	// The chain ends at the stream's first frame, not at its headers. Should
	// the wait for it run long, the response is committed as a 200 stream and
	// a keep-alive line goes out (see streamKeepAlive); a failure of the chain
	// is then told in-band instead of by status code.
	alive := newStreamKeepAlive(c, func(route *router.RouteResult) {
		startAnthropicStream(c)
		setFallbackHeaders(c, route.ProviderModel, 0)
	})
	result, err := h.svc.StreamChatWithConnect(alive.ctx(), req, func(ctx context.Context, event service.StreamEvent) bool {
		select {
		case <-ctx.Done():
			clientGone = true
			return false
		default:
		}

		// Extract checkable fragments from content_block_delta AND
		// content_block_start events (parsed once, used for TTFT + guardrail +
		// content log). Block-start kinds: 3=text, 5=tool_use input, 4=thinking;
		// delta kinds: 0=text, 1=partial_json, 2=thinking.
		var deltaText, partialJSON, thinkingText string
		var startText, startInput, startThinking string
		blockIdx := -1
		switch event.Event {
		case "content_block_delta":
			var delta struct {
				Index int             `json:"index"`
				Delta json.RawMessage `json:"delta"`
			}
			if json.Unmarshal([]byte(event.Data), &delta) == nil {
				blockIdx = delta.Index
				var d struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					PartialJSON string `json:"partial_json"`
					Thinking    string `json:"thinking"`
				}
				if json.Unmarshal(delta.Delta, &d) == nil {
					switch d.Type {
					case "text_delta":
						deltaText = d.Text
					case "input_json_delta":
						partialJSON = d.PartialJSON
					case "thinking_delta":
						thinkingText = d.Thinking
					}
				}
			}
		case "content_block_start":
			var start struct {
				Index int `json:"index"`
				Block struct {
					Type     string          `json:"type"`
					Name     string          `json:"name,omitempty"`
					Text     string          `json:"text"`
					Thinking string          `json:"thinking"`
					Input    json.RawMessage `json:"input"`
				} `json:"content_block"`
			}
			if json.Unmarshal([]byte(event.Data), &start) == nil && start.Block.Type != "" {
				blockIdx = start.Index
				switch start.Block.Type {
				case "text":
					startText = start.Block.Text
				case "tool_use":
					if len(start.Block.Input) > 0 {
						startInput = string(start.Block.Input)
					}
					if start.Block.Name != "" {
						streamToolNames = append(streamToolNames, start.Block.Name)
					}
				case "thinking":
					startThinking = start.Block.Thinking
				}
			}
		}
		if (deltaText != "" || partialJSON != "" || thinkingText != "" || startText != "" || startInput != "" || startThinking != "") && firstTokenAt.IsZero() {
			firstTokenAt = time.Now()
		}

		if grWrapper != nil && strictMode {
			// Strict mode: buffer the raw event; nothing reaches the client
			// before StrictFinish clears it (check-before-emit). Cap overflow
			// fails closed by stopping the pull.
			if !grWrapper.BufferEvent(event.Event, event.Data) {
				strictOverflow = true
				return false
			}
			if blockIdx >= 0 {
				key := fmt.Sprintf("b%d", blockIdx)
				if (deltaText != "" && grWrapper.RecordDelta(key, 0, deltaText)) ||
					(partialJSON != "" && grWrapper.RecordDelta(key, 1, partialJSON)) ||
					(thinkingText != "" && grWrapper.RecordDelta(key, 2, thinkingText)) ||
					(startText != "" && grWrapper.RecordDelta(key, 3, startText)) ||
					(startInput != "" && grWrapper.RecordDelta(key, 5, startInput)) ||
					(startThinking != "" && grWrapper.RecordDelta(key, 4, startThinking)) {
					strictOverflow = true
					return false
				}
			}
			if event.Event == "message_stop" {
				messageStopSent = true
			}
			if h.usageSvc.IsContentLogEnabled() && deltaText != "" && modelRespBuf.Len() < maxResponseBuffer {
				modelRespBuf.WriteString(deltaText)
			}
			return true
		}

		// Response-side stream guardrail check (window mode): accumulate
		// text, tool-input JSON and thinking fragments (deltas AND block-start
		// initial content), check each window.
		if grWrapper != nil {
			if deltaText != "" {
				grWrapper.Append(deltaText)
			}
			if partialJSON != "" {
				grWrapper.Append(partialJSON)
			}
			if thinkingText != "" {
				grWrapper.Append(thinkingText)
			}
			if startText != "" {
				grWrapper.Append(startText)
			}
			if startInput != "" {
				grWrapper.Append(startInput)
			}
			if startThinking != "" {
				grWrapper.Append(startThinking)
			}
			if grWrapper.BufferLen() >= grWrapper.WindowSize() {
				blocked, grResult := grWrapper.CheckText(ctx, grWrapper.BufferText())
				grWrapper.Slide()
				if blocked {
					c.Set("guardrail_triggered", true)
					c.Set("guardrail_rule", grResult.RuleName)
					if grResult.Action == "mask" && grResult.MaskedContent != "" {
						maskData, _ := json.Marshal(map[string]any{
							"type":  "content_block_delta",
							"delta": map[string]any{"type": "text_delta", "text": grResult.MaskedContent},
						})
						if _, werr := fmt.Fprintf(c.Writer, "event: content_block_delta\ndata: %s\n\n", maskData); werr != nil {
							slog.Debug("anthropic stream: write failed, stopping", "error", werr)
							clientGone = true
							return false
						}
						flusher.Flush()
						return true
					}
					reason := "blocked by guardrail"
					errData, _ := json.Marshal(map[string]any{
						"type":  "error",
						"error": map[string]any{"type": "guardrail_blocked", "message": reason},
					})
					_, werr := fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", errData)
					if _, werr2 := fmt.Fprintf(c.Writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"); werr2 != nil {
						werr = werr2
					}
					if werr != nil {
						slog.Debug("anthropic stream: write failed, stopping", "error", werr)
					}
					messageStopSent = true
					guardrailStopped = true
					flusher.Flush()
					return false
				}
			}
		}

		if _, werr := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event.Event, event.Data); werr != nil {
			if middleware.StreamStoppedByGate(c) {
				// The route's output gate refused this event and cancelled the
				// request (incremental inspection): the guardrail ended the
				// stream, as the wrapper's own verdict would have.
				guardrailStopped = true
			}
			clientGone = true
			// Client is gone (or the write failed) â stop pulling from upstream.
			slog.Debug("anthropic stream: write failed, stopping", "error", werr)
			return false
		}
		flusher.Flush()

		if event.Event == "message_stop" {
			messageStopSent = true
		}

		if h.usageSvc.IsContentLogEnabled() && deltaText != "" && modelRespBuf.Len() < maxResponseBuffer {
			modelRespBuf.WriteString(deltaText)
		}
		return true
	}, func(route *router.RouteResult, fallbackCount int) {
		// Connection (and any fallback) has settled but no event has been written yet,
		// so route-dependent headers can still take effect before the streamed body.
		startAnthropicStream(c)
		setFallbackHeaders(c, route.ProviderModel, fallbackCount)
	}, sessionID, orgID)

	// C6-closure: publish token usage on every exit so ReportTokens can reconcile
	// the TPM reservation made by TPMLimit. Early returns below (guardrail final
	// block, stream error) used to skip c.Set("input_tokens"/"output_tokens"),
	// leaking the reservation. The normal path sets them inline first; this defer
	// only backfills the early-return cases.
	defer func() {
		if _, ok := c.Get("input_tokens"); ok {
			return
		}
		// A failed upstream leaves result nil: the reservation is still
		// reconciled, on the request's estimate (the same number the
		// non-stream failure path reports).
		var it, ot int
		var inPrice, outPrice float64
		if result != nil {
			it, ot = result.InputTokens, result.OutputTokens
			inPrice, outPrice = result.InputPrice, result.OutputPrice
		}
		if it == 0 {
			it = estimateAnthropicInputTokens(req)
		}
		c.Set("input_tokens", it)
		c.Set("output_tokens", ot)
		c.Set("input_price", inPrice)
		c.Set("output_price", outPrice)
	}()

	// Response-side guardrail verdict.
	if strictOverflow {
		guardrailStopped = true
		// Strict buffer cap exceeded â fail closed; buffered content dropped.
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", "guardrail_stream_cap")
		errData, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "guardrail_blocked", "message": "streamed response exceeds strict-mode guardrail buffer limit"},
		})
		fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", errData)
		if !messageStopSent {
			fmt.Fprintf(c.Writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			messageStopSent = true
		}
		flusher.Flush()
	} else if grWrapper != nil && strictMode && err == nil {
		// Strict: the one and only release decision. Nothing was written
		// before this point.
		decision, events, grRes := grWrapper.StrictFinish(c.Request.Context())
		if decision == guardrail.StrictBlock {
			guardrailStopped = true
			if grRes != nil {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grRes.RuleName)
			}
			errData, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": map[string]any{"type": "guardrail_blocked", "message": "blocked by guardrail"},
			})
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", errData)
			if !messageStopSent {
				fmt.Fprintf(c.Writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				messageStopSent = true
			}
			flusher.Flush()
		} else {
			if decision == guardrail.StrictMasked && grRes != nil {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grRes.RuleName)
			}
			for _, ev := range events {
				if _, werr := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", ev.Name(), ev.Data()); werr != nil {
					clientGone = true
					slog.Debug("anthropic stream: write failed during strict release", "error", werr)
					break
				}
			}
			flusher.Flush()
		}
	} else if grWrapper != nil && !strictMode && grWrapper.BufferLen() > 0 {
		// Window mode final-drain: check any remaining buffered content.
		blocked, grResult := grWrapper.FinalCheck(c.Request.Context(), grWrapper.BufferText())
		if blocked && grResult != nil {
			guardrailStopped = true
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", grResult.RuleName)
			if grResult.Action == "mask" && grResult.MaskedContent != "" {
				maskData, _ := json.Marshal(map[string]any{
					"type":  "content_block_delta",
					"delta": map[string]any{"type": "text_delta", "text": grResult.MaskedContent},
				})
				fmt.Fprintf(c.Writer, "event: content_block_delta\ndata: %s\n\n", maskData)
				if !messageStopSent {
					fmt.Fprintf(c.Writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				}
				flusher.Flush()
				// Upstream tokens were already consumed â fall through to
				// submitUsage so the request is recorded.
				messageStopSent = true
			} else {
				reason := "blocked by guardrail"
				errData, _ := json.Marshal(map[string]any{
					"type":  "error",
					"error": map[string]any{"type": "guardrail_blocked", "message": reason},
				})
				fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", errData)
				if !messageStopSent {
					fmt.Fprintf(c.Writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				}
				flusher.Flush()
				// Upstream tokens were already consumed â fall through to
				// submitUsage so the request is recorded.
				messageStopSent = true
			}
		}
	}

	if err != nil {
		if errors.Is(err, service.ErrModalityMismatch) {
			// P3 race path (stream): the mapping was reclassified under it.
			// No byte went out, so it is the same 400 as on the non-stream path.
			logRequestStageError(h.usageSvc, c, "anthropic", req.Model, http.StatusBadRequest, "invalid_request_error", "resolve", service.ErrModalityMismatch.Error())
			writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", service.ErrModalityMismatch.Error())
			return
		}
		if !c.Writer.Written() {
			// Nothing went out yet: the failure is answered as the non-stream
			// path answers it — its own status code, an upstream verdict on the
			// request in the upstream's words, Retry-After where there is one.
			// Chat answers it before its stream starts the same way. A 200
			// carrying an error event gave clients no status to act on.
			h.logFailure(c, req.Model, gatewayErrorStatus(err), start, err, sessionID)
			h.writeError(c, err, req.Model)
			return
		}
		logChainFailure("stream error", err, "model", req.Model)
		h.logFailure(c, req.Model, gatewayErrorStatus(err), start, err, sessionID)
		// The SSE error event carries the error object under "error" (the
		// shape every other site and the Anthropic SDKs read); a flat
		// {"type":"api_error"} top level left clients without a message.
		errData, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": anthropicErrorType(err), "message": safeProviderError(err)},
		})
		fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", errData)
		flusher.Flush()
		return
	}

	alive.noteFallbackStream(result.ModelUsed, result.FallbackCount)

	// Graceful degradation: if the upstream stream ended without a terminal message_stop
	// (mid-stream disconnect), emit a structured stream_interrupted event so clients can
	// tell a truncation from a clean finish, then close with message_stop.
	if !messageStopSent {
		slog.Warn("anthropic stream ended without message_stop, sending graceful end",
			"provider", result.ProviderName,
			"output_tokens", result.OutputTokens)
		writeStreamInterruptedAnthropic(c.Writer)
		flusher.Flush()
	}

	c.Set("provider", result.ProviderName)
	c.Set("input_tokens", result.InputTokens)
	c.Set("output_tokens", result.OutputTokens)
	c.Set("input_price", result.InputPrice)
	c.Set("output_price", result.OutputPrice)
	c.Set("usage_logged", true)
	c.Set("cache_read_tokens", result.CacheReadTokens)
	c.Set("cache_creation_tokens", result.CacheCreationTokens)
	c.Set("cache_creation_1h_tokens", result.CacheCreation1hTokens)

	// Cache-aware cost (see the non-stream path): keeps the usage row and
	// ReportBudgetUsage on the same number, 1-hour cache writes included.
	cc := result.CachePricing.CostWithTTL(result.InputTokens, result.OutputTokens,
		result.CacheReadTokens, result.CacheCreationTokens, result.CacheCreation1hTokens, result.InputPrice, result.OutputPrice)
	c.Set("cost", cc.Cost)

	// A stream that reached its terminal marker completed, though the client
	// closed the connection on seeing it; one that did not was cut by the
	// upstream or abandoned by the client (a cancelled request).
	clientGone = clientGone || (!result.TerminalSeen && c.Request.Context().Err() != nil)

	entry := &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "anthropic",
		ModelRequested:             req.Model,
		ModelUsed:                  result.ModelUsed,
		ProviderID:                 result.ProviderID,
		TokensEstimated:            result.UsageEstimated,
		StreamEnd:                  streamEndOf(result.TerminalSeen, guardrailStopped, clientGone),
		ProviderAccountID:          result.ProviderAccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                result.AffinityHit,
		APIKeyID:                   apiKeyID,
		TeamID:                     teamID,
		OrgID:                      orgID,
		InputTokens:                result.InputTokens,
		OutputTokens:               result.OutputTokens,
		InputPrice:                 result.InputPrice,
		OutputPrice:                result.OutputPrice,
		PricingDetail:              datatypes.JSON(result.PricingDetail),
		LatencyMs:                  result.LatencyMs,
		FirstTokenMs:               firstTokenMsValue(start, firstTokenAt),
		StatusCode:                 http.StatusOK,
		// M0: strips audit rides the attempts timeline even on success.
		Attempts:        attemptsJSON(result.Attempts),
		FallbackCount:   result.FallbackCount,
		RetryCount:      result.RetryCount,
		ReasoningTokens: result.ReasoningTokens,
		CacheReadTokens: result.CacheReadTokens,
		// 断点 A 修复(非流+流式):成本已按写入 1.25× 计(result.CachePricing，默认即 Anthropic 价目表),
		// 列此前唯独不落——usage_logs.cache_creation_tokens 在 Anthropic 方向恒 0。
		CacheCreationTokens:      result.CacheCreationTokens,
		CacheCreation1hTokens:    result.CacheCreation1hTokens,
		EngineCacheCreatedTokens: result.EngineCacheCreatedTokens,
		SessionID:                sessionID,
		TemplateID:               templateID,
		PriceMultiplier:          priceMult,
		PrecomputedCost:          cc.Cost,
		CacheDiscount:            &cc.Discount,
		PricingInputs:            service.TokenPricingInputs(result.CachePricing, 1),
	}
	submitAttributedUsage(h.usageSvc, c, entry, func() {
		if v, ok := c.Get("guardrail_triggered"); ok {
			if b, _ := v.(bool); b {
				entry.GuardrailTriggered = true
			}
		}
		if v, ok := c.Get("guardrail_rule"); ok {
			if s, _ := v.(string); s != "" {
				entry.GuardrailRule = s
			}
		}
		if v, ok := c.Get("guardrail_truncated"); ok {
			if b, _ := v.(bool); b {
				entry.GuardrailTruncated = true
			}
		}
		if v, ok := c.Get("agent_type"); ok {
			if s, _ := v.(string); s != "" {
				entry.AgentType = s
			}
		}
		if v, ok := c.Get("security_events"); ok {
			if d, _ := v.(datatypes.JSON); d != nil {
				entry.SecurityEvents = d
			}
		}
		if v, ok := c.Get("cache_hit"); ok {
			if b, _ := v.(bool); b {
				entry.CacheHit = true
			}
		}
		if h.usageSvc.IsContentLogEnabled() {
			entry.UserMessage = truncateContent(extractLastUserMessage(req.Messages))
			entry.ModelResponse = truncateContent(modelRespBuf.String())
		}
		observeTools(h.toolObs, buildAnthropicToolObservation(toolsetInput{
			keyID:    apiKeyID,
			teamID:   teamID,
			orgID:    orgID,
			model:    result.ModelUsed,
			cacheHit: entry.CacheHit,
			invoked:  streamToolNames,
		}, req, nil))
		// Stream: UsageFromUpstr marks real upstream usage â the translator seeds
		// InputTokens with an estimate that must not feed calibration.
		BuildContextAnalysisResult(contextAnalysisInput{
			anthropicReq:   req,
			maxContext:     maxCtx,
			maxTokens:      req.MaxTokens,
			modelUsed:      result.ModelUsed,
			observeFn:      calibrationObserveOf(h.calibration),
			factorFn:       calibrationFactorOf(h.calibration),
			inputFromUpstr: result.UsageFromUpstr,
			inputTokens:    result.InputTokens,
		}).apply(entry)
	})
}

// gatewayErrorStatus maps a GatewayService error to the client-facing HTTP
// status. Shared by writeError and logFailure so the client response and the
// usage log always record the same code (the log previously hardcoded 502,
// masking upstream 400s as server errors).
func gatewayErrorStatus(err error) int {
	status := http.StatusInternalServerError

	switch {
	case errors.Is(err, translator.ErrMissingModel),
		errors.Is(err, translator.ErrMissingMessages),
		errors.Is(err, translator.ErrMissingMaxTokens):
		status = http.StatusBadRequest
	case errors.Is(err, router.ErrProRequired), errors.Is(err, router.ErrZoneUnavailable):
		// Tier gate, or a compute-zone pin with no servable channel there
		// (000141): policy refusals, not server failures — same mapping as the
		// OpenAI path's resolveErrorStatus.
		status = http.StatusForbidden
	case errors.Is(err, router.ErrNoActiveProvider), errors.Is(err, router.ErrResolveDegraded):
		// Model exists but every route is circuit-open/tier-gated, or the
		// mapping lookup itself failed: temporary server condition, not a
		// client error — same mapping as the OpenAI path's resolveErrorStatus.
		status = http.StatusServiceUnavailable
	case errors.Is(err, router.ErrModelNotFound):
		// No mapping for the model at all: a fact about the request, the same
		// 404 the OpenAI path answers. It was left to the default — a 500
		// api_error, which SDKs retry.
		status = http.StatusNotFound
	}

	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.StatusCode {
		case http.StatusTooManyRequests:
			status = http.StatusTooManyRequests
		case http.StatusUnauthorized, http.StatusForbidden:
			status = http.StatusBadGateway
		case http.StatusBadRequest:
			status = http.StatusBadRequest
		case http.StatusUnprocessableEntity:
			// An upstream 422 is the upstream rejecting the request, not a
			// gateway failure: agent clients handle it like a 400.
			status = http.StatusUnprocessableEntity
		}
		// So is any other verdict on the request itself — 413, 415, a 404 for
		// a resource the request named. They used to be answered 500.
		if provider.RequestRejection(err) {
			status = providerErr.StatusCode
		}
	}
	// A refused pay-as-you-go overflow is the gateway's verdict, not an
	// upstream status: 429 for the budget, 503 when enforcement was down.
	var overflow *service.OverflowBlockedError
	if errors.As(err, &overflow) {
		status = overflow.HTTPStatus()
	}

	return status
}

// anthropicErrorType is the error object's type of a gateway failure: the
// Anthropic vocabulary for upstream conditions, the gate's own type for a
// refused overflow (so the client can tell the pool running dry from an
// upstream refusal). An upstream client rejection carries the upstream's own
// type (the Anthropic convention is invalid_request_error; it used to be
// reported as api_error on every 400).
func anthropicErrorType(err error) string {
	var overflow *service.OverflowBlockedError
	if errors.As(err, &overflow) {
		return overflow.Type()
	}
	switch {
	case providerRateLimited(err):
		return "rate_limit_error"
	case errors.Is(err, router.ErrNoActiveProvider):
		return "overloaded_error"
	case errors.Is(err, router.ErrModelNotFound):
		return "not_found_error"
	case errors.Is(err, router.ErrProRequired), errors.Is(err, router.ErrZoneUnavailable):
		return "permission_error"
	}
	if pe, ok := upstreamClientRejection(err); ok {
		return upstreamErrorType(pe, isContextLengthRejection(pe))
	}
	return "api_error"
}

// requestEnvelope returns the request's admission envelope from the gin
// context (nil when the admission middleware did not run or carried nothing).
func requestEnvelope(c *gin.Context) *domain.ProtocolExtensions {
	if c == nil {
		return nil
	}
	if v, ok := c.Get(middleware.AdmissionEnvelopeKey); ok {
		ext, _ := v.(*domain.ProtocolExtensions)
		return ext
	}
	return nil
}

func (h *AnthropicHandler) writeError(c *gin.Context, err error, model string) {
	logChainFailure("gateway error", err, "model", model)
	// Upstream 429 must surface as rate_limit_error + Retry-After so clients
	// can back off with correct semantics instead of treating it as a generic
	// API failure.
	if providerRateLimited(err) {
		providerRetryAfterHeader(c, err)
	}
	passThroughShouldRetry(c, err)
	// Gateway-side temporary rejections carry a backoff hint too.
	resolveRetryAfterHeader(c, err)
	writeUpstreamFailure(c, err)
}

// writeUpstreamFailure writes the Anthropic error envelope for err. An upstream
// client rejection passes through with the upstream's own wording (normalized
// into the form agent clients recover on — see upstream_rejection.go); every
// other failure keeps the gateway's message.
func writeUpstreamFailure(c *gin.Context, err error) {
	status, msg, errType := gatewayErrorStatus(err), resolveErrorMessage(err), anthropicErrorType(err)
	if pe, ok := upstreamClientRejection(err); ok {
		var tooLong bool
		msg, tooLong = normalizeUpstreamRejection(pe, resolveErrorMessage(err), requestEnvelope(c))
		errType = upstreamErrorType(pe, tooLong)
	}
	noteUpstreamRejection(c, err)
	writeAnthropicError(c, status, errType, msg)
}

// startAnthropicStream writes the status and headers of a messages stream. It
// runs once the upstream has taken the request: until then nothing is set, so
// a failure on the way can still be answered with a real status code.
func startAnthropicStream(c *gin.Context) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
}

// writeAnthropicError writes the Anthropic error envelope with an explicit
// status. It also serves the stream path before any SSE byte was written, so
// an upstream rejection of a streaming request is a real 4xx response rather
// than a 200 carrying an error event — agent clients recover on the status.
func writeAnthropicError(c *gin.Context, status int, errType, msg string) {
	c.Header("Content-Type", "application/json")
	c.JSON(status, gin.H{
		"type":  "error",
		"error": gin.H{"type": errType, "message": msg},
	})
}

// maskJoinedRange applies non-overlapping guardrail spans to the [start,end)
// fragment of a joined content string and returns the masked fragment, or nil
// when no span touches the range.
func maskJoinedRange(content string, spans []guardrail.Span, start, end int) *string {
	var b strings.Builder
	touched := false
	last := start
	for _, sp := range spans {
		if sp.End <= start || sp.Start >= end {
			continue
		}
		touched = true
		s := sp.Start
		if s < start {
			s = start
		}
		e := sp.End
		if e > end {
			e = end
		}
		if s > last {
			b.WriteString(content[last:s])
		}
		b.WriteString(sp.Replacement)
		last = e
	}
	if !touched {
		return nil
	}
	if last < end {
		b.WriteString(content[last:end])
	}
	out := b.String()
	return &out
}

// idemReplayPassesGuardrail re-checks an idempotency-cached body against the
// current response-direction policy before replaying it. True when guardrails
// are off or the body passes; false when the body is blocked, needs masking,
// or the check failed fail-closed — the caller must REJECT the replay with an
// error, never fall through: an idempotent replay must not re-execute the
// original (possibly side-effecting) operation under a changed policy.
func idemReplayPassesGuardrail(c *gin.Context, svc *guardrail.GuardrailService, body []byte, model, prompt string) bool {
	if svc == nil || !svc.IsEnabled() {
		return true
	}
	text := extractGuardrailTextFromBody(body, c.Request.URL.Path)
	if text == "" {
		return true
	}
	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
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
		Prompt:    prompt,
	})
	if err != nil {
		if svc.IsFailOpen() {
			return true
		}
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
		c.Set("guardrail_truncated", true)
	}
	if result.Blocked || result.Action == "mask" {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", result.RuleName)
		return false
	}
	return true
}

// extractGuardrailTextFromBody pulls the checkable text of a serialized
// chat/completions or messages response body.
func extractGuardrailTextFromBody(body []byte, path string) string {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	var parts []string
	if strings.HasSuffix(path, "/v1/chat/completions") {
		var choices []struct {
			Message struct {
				Content          json.RawMessage `json:"content"`
				Refusal          string          `json:"refusal"`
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
			var s string
			if json.Unmarshal(ch.Message.Content, &s) == nil && s != "" {
				parts = append(parts, s)
			} else {
				var contentParts []map[string]json.RawMessage
				if json.Unmarshal(ch.Message.Content, &contentParts) == nil {
					for _, p := range contentParts {
						var t string
						if json.Unmarshal(p["text"], &t) == nil && t != "" {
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
			if ch.Message.Refusal != "" {
				parts = append(parts, ch.Message.Refusal)
			}
			for _, tc := range ch.Message.ToolCalls {
				if tc.Function.Arguments != "" {
					parts = append(parts, canonicalArgsJSON(tc.Function.Arguments))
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
		if json.Unmarshal(root["content"], &resp.Content) != nil {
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
					parts = append(parts, canonicalArgsJSON(string(b.Input)))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// responseCheckCtx returns the context for a response-direction guardrail
// check with the configured response budget applied.
func responseCheckCtx(c *gin.Context, svc *guardrail.GuardrailService) (context.Context, context.CancelFunc) {
	ctx := c.Request.Context()
	if svc != nil {
		if budget := svc.ResponseBudgetMs(); budget > 0 {
			return context.WithTimeout(ctx, time.Duration(budget)*time.Millisecond)
		}
	}
	return ctx, func() {}
}

// canonicalArgsJSON decodes and re-encodes a JSON arguments/input string so
// escaped sequences (\uXXXX) are checked in DECODED form: a tool receiving
// {"value":"SE\u0043RET"} sees "SECRET", so detection must too. Masked
// rewrites are written back in this canonical form (validated as JSON).
func canonicalArgsJSON(raw string) string {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return raw
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return raw
}
