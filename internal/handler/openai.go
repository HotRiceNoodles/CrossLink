package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/datatypes"
)

type OpenAIHandler struct {
	resolver      *router.Resolver
	health        *provider.HealthTracker
	usageSvc      *service.UsageService
	latencySvc    *service.LatencyService
	activeTracker service.ProviderLoadTracker
	idemCache     *service.IdempotencyCache
	budget        *provider.RetryBudget
	guardrailSvc  *guardrail.GuardrailService
	classifier    *service.ErrorClassifier
	guardRDB      *redis.Client               // P3a: per-(provider,model) guardrail counters; nil = disabled
	guardExceed   service.GuardExceedHook     // told when a dispatch pushes a cap over; nil = count-only
	budgetSvc     *service.BudgetService      // pre-request budget reservation (C5); nil = disabled
	calibration   *service.CalibrationService // context analysis calibration; nil = disabled (Task 9 wires it)
	toolObs       domain.ToolObserver         // agent toolset profiling seam (Pro overlay); nil = disabled
}

func NewOpenAIHandler(resolver *router.Resolver, usageSvc *service.UsageService, latencySvc *service.LatencyService, _ interface{}, activeTracker service.ProviderLoadTracker, idemCache *service.IdempotencyCache, budget *provider.RetryBudget, guardrailSvc *guardrail.GuardrailService) *OpenAIHandler {
	h := &OpenAIHandler{
		resolver:      resolver,
		usageSvc:      usageSvc,
		latencySvc:    latencySvc,
		activeTracker: activeTracker,
		idemCache:     idemCache,
		budget:        budget,
		guardrailSvc:  guardrailSvc,
	}
	if resolver != nil {
		h.health = resolver.Health()
	}
	return h
}

// SetClassifier injects the error classifier used by fallback engines created by this
// handler (NB1 injection chain).
func (h *OpenAIHandler) SetClassifier(c *service.ErrorClassifier) { h.classifier = c }

// SetGuardRDB injects the Redis client used for P3a per-(provider,model)
// guardrail counters. nil disables the guardrails (no-op on dispatch).
func (h *OpenAIHandler) SetGuardRDB(rdb *redis.Client) { h.guardRDB = rdb }

// SetGuardExceed injects the hook told when a dispatch pushes a
// per-(provider, model) cap over. nil leaves the counters count-only.
func (h *OpenAIHandler) SetGuardExceed(fn service.GuardExceedHook) { h.guardExceed = fn }

// SetBudgetSvc injects the budget service used for pre-request budget
// reservation (concurrency-safe enforcement, C5). Optional; nil disables it.
func (h *OpenAIHandler) SetBudgetSvc(b *service.BudgetService) { h.budgetSvc = b }

// SetCalibration injects the token-estimation calibration service
// (context analysis). Optional; nil disables calibration.
func (h *OpenAIHandler) SetCalibration(c *service.CalibrationService) { h.calibration = c }

// SetToolObserver injects the agent toolset profiling observer (commercial
// overlay seam). Optional; nil (Community) disables observation entirely.
func (h *OpenAIHandler) SetToolObserver(o domain.ToolObserver) { h.toolObs = o }

func (h *OpenAIHandler) logFailure(c *gin.Context, reqModel string, statusCode int, start time.Time, routes []*router.RouteResult, result *service.FallbackResult, retryCount int, sessionID string) {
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
	var providerID, accountID int64
	var affinityHit bool
	if route := service.LastAttemptRoute(result, routes); route != nil {
		providerID = route.ProviderRow.ID
		accountID, affinityHit = route.AccountID, route.AffinityHit
	}
	// Error observability L1/L1.5: sanitized upstream message, status/type/
	// code/param and the failure stage. L2: per-provider attempt timeline.
	det := errorInfo(result.FinalError)
	attempts := attemptsJSON(result.Attempts)
	c.Set("usage_logged", true)
	submitAttributedUsage(h.usageSvc, c, &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "openai",
		ModelRequested:             reqModel,
		ProviderID:                 providerID,
		ProviderAccountID:          accountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                affinityHit,
		APIKeyID:                   keyID,
		TeamID:                     teamID,
		OrgID:                      orgID,
		StatusCode:                 statusCode,
		ErrorType:                  failureErrorType(result.FinalError),
		ErrorMessage:               det.Message,
		UpstreamStatus:             det.UpstreamStatus,
		UpstreamErrorCode:          det.Code,
		UpstreamErrorType:          det.Type,
		UpstreamErrorParam:         det.Param,
		ErrorStage:                 det.Stage,
		Attempts:                   attempts,
		LatencyMs:                  time.Since(start).Milliseconds(),
		FallbackCount:              result.FallbackCount,
		RetryCount:                 retryCount,
		SessionID:                  sessionID,
		TemplateID:                 templateID,
		PriceMultiplier:            priceMult,
	}, nil)
}

func extractLastOpenAIUserMessage(messages []domain.OpenAIMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return domain.ContentText(messages[i].Content)
		}
	}
	return ""
}

const maxRequestBody = 10 << 20   // 10 MB
const maxResponseBuffer = 1 << 20 // 1 MB buffer cap for content logging

// estimateOpenAIInputTokens rough-estimates the input token count of an OpenAI
// chat request, for pre-request budget reservation (C5). Mirrors the post-stream
// fallback estimation; precision is not critical — the reservation is reconciled
// against actual cost after the response.
// estimateOpenAIInputTokens is the gateway's estimate of a chat request's
// input tokens, for a turn the upstream reported no usage for
// (service.EstimateChatInputTokens).
func estimateOpenAIInputTokens(req *domain.OpenAIRequest) int {
	return service.EstimateChatInputTokens(req)
}

func (h *OpenAIHandler) HandleChatCompletions(c *gin.Context) {
	var body []byte
	if cached := middleware.GetBodyBytes(c); cached != nil {
		body = cached
	} else {
		var err error
		body, err = io.ReadAll(io.LimitReader(c.Request.Body, maxRequestBody))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": map[string]string{"message": "failed to read body"}})
			return
		}
	}

	var req domain.OpenAIRequest
	if err := json.Unmarshal(body, &req); err != nil {
		logRequestStageError(h.usageSvc, c, "openai", req.Model, http.StatusBadRequest, "invalid_request_error", "request", err.Error())
		c.JSON(http.StatusBadRequest, gin.H{"error": map[string]string{"message": "invalid json"}})
		return
	}

	// M3 admission (design §1/§2): reuse the pre-cache middleware's envelope
	// when present; the local fallback covers direct handler invocations.
	if v, ok := c.Get(middleware.AdmissionEnvelopeKey); ok {
		if env, valid := v.(*domain.ProtocolExtensions); valid {
			req.Extensions = env
		}
	} else if ext, aerr := admission.Admit("openai", body, ""); aerr != nil {
		middleware.NoteRefused(c, "openai", aerr)
		logRequestStageError(h.usageSvc, c, "openai", req.Model, http.StatusBadRequest, "invalid_request_error", "request", aerr.Error())
		c.JSON(http.StatusBadRequest, gin.H{"error": map[string]string{"message": aerr.Error()}})
		return
	} else if ext != nil {
		req.Extensions = ext
	}
	// reasoning.effort ≡ reasoning_effort (admission rule): lift the admitted
	// value into the native field, so everything downstream — wire
	// serialization, routing, budget, cache — sees a plain reasoning_effort
	// request.
	admission.LiftReasoningEffort(&req, req.Extensions)

	start := time.Now()

	c.Set("model", req.Model)
	c.Set("stream", req.Stream)

	orgID := c.GetInt64("org_id")
	// Modality guard: a capability alias must match this endpoint's modality.
	if !guardCapabilityModality(c, h.resolver, h.usageSvc, "openai", req.Model, domain.ModalityText, rejectModalityOpenAI) {
		return
	}

	// KV-cache affinity (plan pools): the key must be in the request context
	// before the first Resolve, which is what prefers the bound account.
	withAffinityKey(c, affinityKeyOpenAI(c, &req))
	// A pricing rule's context tier is chosen at routing on this estimate and
	// re-checked at settlement with the tokens the upstream reports.
	c.Request = c.Request.WithContext(pricing.WithInputEstimate(c.Request.Context(), estimateOpenAIInputTokens(&req)))

	if req.Model == "" {
		logRequestStageError(h.usageSvc, c, "openai", req.Model, http.StatusBadRequest, "invalid_request_error", "request", errMissingModel.Error())
		c.JSON(http.StatusBadRequest, openAIMissingModelBody())
		return
	}
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil {
		logRequestStageError(h.usageSvc, c, "openai", req.Model, resolveErrorStatus(err), "resolve_error", "resolve", err.Error())
		resolveRetryAfterHeader(c, err)
		c.JSON(resolveErrorStatus(err), resolveErrorBody(err))
		return
	}
	// Routing trace (000141): captured synchronously here, before any
	// goroutine — gin.Context dies with the request.
	noteRoutingDecision(c, routes)

	// Context analysis inputs, captured synchronously (gin.Context must not be
	// read inside the async submitUsage closure).
	var maxCtx *int
	maxOut := 0
	if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > 0 {
		maxOut = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxOut = *req.MaxTokens
	}

	// C5/M5: concurrency-safe budget reservation against the CEILING price of
	// the expanded fallback chain (cheapest-primary failover to a pricier
	// fallback must not spend past the reservation). Aborts with
	// budget_exceeded before any upstream call if a level would be exceeded.
	// A chain that starts in a plan pool defers its reservation to the
	// overflow gate instead (reserveBudgetPlanAware).
	// Reverse mapping (2026-11-26): effort-carrying envelopes (openai-native
	// reasoning_effort/response_format envelope-ized at admission) gate the
	// same way — expand → filter → reserve AND execute the filtered set; an
	// empty filtered chain is the stable gateway 400.
	execRoutes := routes
	if len(routes) > 0 {
		maxCtx = routes[0].MaxContext
		expanded := service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
		if len(expanded) == 0 {
			expanded = routes
		}
		// P3 modality gate (design §5.2): chat serves ""|"text" mappings only;
		// every route explicitly otherwise = stable 400 (GatewayService
		// re-applies the same gate on its own resolve — same double-gate
		// pattern as effort eligibility).
		if gated, gerr := service.GateRoutesForText(expanded); gerr != nil {
			logRequestStageError(h.usageSvc, c, "openai", req.Model, http.StatusBadRequest, "invalid_request_error", "resolve", gerr.Error())
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": gerr.Error()}})
			return
		} else {
			expanded = gated
		}
		// output_config eligibility: the routes that can carry the field come
		// first, before the reservation (GatewayService re-applies the same
		// filter on its own resolve — the same double-gate pattern as the
		// modality gate above). A chain with no such route is left as
		// configured — the request still goes out.
		expanded, _ = service.FilterEffortEligibleRoutes(expanded, req.Extensions)
		if !reserveBudgetPlanAware(c, h.budgetSvc, estimateOpenAIInputTokens(&req), maxOut, expanded) {
			return
		}
		execRoutes = expanded
	}

	sessionID := c.GetHeader("X-Session-ID")

	if req.Stream {
		h.handleStream(c, execRoutes, &req, maxCtx, maxOut, start, sessionID)
		return
	}

	h.handleNonStream(c, execRoutes, &req, maxCtx, maxOut, start, sessionID)
}

// idemOpenAIBodyFingerprint binds an idempotency entry to the request shape:
// the parsed struct re-marshals deterministically, so equivalent bodies share
// a fingerprint while any semantic difference (model, params, messages)
// changes it (Phase-1 checklist §6.2 same-key-different-body conflict).
// idemOpenAIBodyFingerprint identifies the request an idempotency entry was
// written for: the parsed body plus the raw carry. Unmodeled top-level fields
// ride the envelope and are forwarded to the upstream (open inbound list), but
// Extensions is json:"-" — the struct alone cannot tell apart two requests
// that differ only in those fields, and a retry that changed one must read as
// a conflict, not a replay. Map keys are marshaled in order and RawMessage
// compacted, so the same fields in another order or spacing fingerprint the
// same. A request that carries nothing unmodeled keeps its historical
// fingerprint.
func idemOpenAIBodyFingerprint(req *domain.OpenAIRequest) string {
	b, _ := json.Marshal(req)
	if ext := req.Extensions; ext != nil && len(ext.RawParams) > 0 {
		raw, _ := json.Marshal(ext.RawParams)
		b = append(b, raw...)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// setFallbackHeaders exposes which model served the request and how many fallbacks
// occurred, so clients can observe failover behavior. The model header is always set
// (the serving model); the count header is only set when at least one fallback happened.
func setFallbackHeaders(c *gin.Context, model string, fallbackCount int) {
	if model != "" {
		c.Header("x-crosslink-fallback-model", model)
	}
	if fallbackCount > 0 {
		c.Header("x-crosslink-fallback-count", strconv.Itoa(fallbackCount))
	}
}

// writeStreamFailure writes the failure of a whole chain into a stream that is
// already out as a 200 — a keep-alive committed it before the first frame
// arrived, so the status can no longer say it. It is the body the status-code
// answer carries, as an in-stream error event and the terminal [DONE].
func writeStreamFailure(w io.Writer, body gin.H) {
	data, _ := json.Marshal(body)
	// Best-effort: these fail only when the client is gone, and the stream is
	// already ending.
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

// writeStreamInterrupted emits a structured SSE error event when the upstream stream
// ends without a terminal [DONE]. Clients get a machine-readable signal instead of a
// silent truncation. Does not alter the SSEChunk protocol — just an extra data line.
func writeStreamInterrupted(w io.Writer) {
	errData, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "stream_interrupted",
			"message": "upstream stream ended unexpectedly",
		},
	})
	fmt.Fprintf(w, "data: %s\n\n", errData)
}

// writeStreamInterruptedAnthropic is the Anthropic-SSE analogue of writeStreamInterrupted:
// a named error event followed by the terminal message_stop so clients observe the
// truncation instead of a silent end.
func writeStreamInterruptedAnthropic(w io.Writer) {
	errData, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "stream_interrupted",
			"message": "upstream stream ended unexpectedly",
		},
	})
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", errData)
	fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func (h *OpenAIHandler) handleNonStream(c *gin.Context, routes []*router.RouteResult, req *domain.OpenAIRequest, maxCtx *int, maxOut int, start time.Time, sessionID string) {
	orgID := c.GetInt64("org_id")
	templateID := readTemplateID(c)
	priceMult := readPriceMultiplier(c)
	// Idempotency cache check
	if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
		var idemKeyID int64
		if key := middleware.GetAPIKeyFromContext(c); key != nil {
			idemKeyID = key.ID
		}
		// Phase-1 replay binding (checklist §6.2): the shared key space is
		// endpoint-scoped and body-fingerprinted — a mismatch is a definite
		// conflict; reply, never re-execute.
		idemFingerprint := idemOpenAIBodyFingerprint(req)
		cached, verdict, conflictReason := h.idemCache.GetVerified(c.Request.Context(), idemKeyID, idemKey, "/v1/chat/completions", idemFingerprint)
		if verdict == service.IdemConflict {
			c.Set("skip_call_count", true) // zero upstream calls, zero new charges
			c.JSON(http.StatusConflict, gin.H{"error": gin.H{"type": "idempotency_conflict", "message": conflictReason}})
			return
		}
		if verdict == service.IdemOK {
			// Re-check the replayed body against the CURRENT response policy —
			// a cached response must never bypass updated guardrail rules. A
			// policy rejection REPLIES with an error: an idempotent replay must
			// never re-execute the (possibly side-effecting) operation.
			// Replay request carries the original user input: pair-review the
			// cached output instead of a degraded promptless check.
			if !idemReplayPassesGuardrail(c, h.guardrailSvc, cached.Body, req.Model, extractLastOpenAIUserMessage(req.Messages)) {
				c.Set("skip_call_count", true) // rejected before any upstream work
				c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "guardrail_blocked", "message": "blocked by guardrail"}})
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
			c.JSON(http.StatusConflict, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": "idempotency key is currently in use by another request",
			}})
			c.Abort()
			return
		}
		defer releaseIdem()
	}

	// Caller (Handle) passes the ALREADY-EXPANDED (and, for effort-carrying
	// requests, already-FILTERED) chain — expanding again here would
	// double-expand fallback models.
	config := service.ResolveFallbackConfig(routes)
	engine := service.NewFallbackEngine(h.health, config)
	engine.SetClassifier(h.classifier)

	var totalRetries int
	// M0 audit: strip batches per attempt (same pattern as GatewayService).
	var stripBatches [][]upstream.ParamStrip
	result := engine.ExecuteNonStream(c.Request.Context(), routes, func(ctx context.Context, route *router.RouteResult) (any, error) {
		reqCopy := *req
		reqCopy.Model = route.ProviderModel
		// M3 §1.3: the shallow struct copy shares the envelope pointer — clone
		// it so per-candidate mutation (overrides/gating below) can never leak
		// into a sibling candidate.
		reqCopy.Extensions = reqCopy.Extensions.Clone()
		// M3.2 execution half (matrix G-R1 audit): model-level
		// request_overrides + dialect-param gating must apply on the
		// openai-chat closures too — previously only the GatewayService
		// (messages) closures applied them, silently ignoring admin
		// overrides on /v1/chat/completions.
		service.ApplyRouteRequestOverrides(&reqCopy, route)
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (concurrency + RPM).
		// Count-only here; enforcement is in P4 via health-score reading the
		// guard:limited flags. defer release() is panic-safe (runs during unwind).
		if h.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := service.AcquireDispatchGuard(ctx, h.guardRDB, pn, route.ProviderModel, service.GuardrailConfig{
					Concurrency: conc, RPM: rpm, OnExceed: service.BindGuardExceed(h.guardExceed, c.GetInt64("org_id"), pn, route.ProviderModel),
				})
				defer release()
			}
		}
		if h.activeTracker != nil {
			h.activeTracker.Incr(ctx, pn)
		}
		retryCfg := route.RetryConfig
		if len(routes) > 1 {
			retryCfg.NumRetries = 0
		}
		var resp *domain.OpenAIResponse
		var attemptStrips []upstream.ParamStrip
		rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
			attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
			attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
			attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
			attemptCtx = upstream.WithStripSink(attemptCtx, &attemptStrips)
			var callErr error
			resp, callErr = route.Provider.Chat(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
			return callErr
		})
		stripBatches = append(stripBatches, attemptStrips)
		totalRetries += rr.RetriesUsed
		if h.activeTracker != nil {
			h.activeTracker.Decr(context.Background(), pn)
		}
		if h.guardRDB != nil {
			service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, rr.Err)
		}
		if rr.Err != nil {
			return nil, rr.Err
		}
		return resp, nil
	})
	service.AttachStripsToAttempts(result.Attempts, stripBatches)

	if result.FinalError != nil {
		logChainFailure("all openai providers failed", result.FinalError, "model", req.Model, "attempts", len(result.Attempts))
		statusCode := mapProviderErrorStatus(result.FinalError)
		h.logFailure(c, req.Model, statusCode, start, routes, result, totalRetries, sessionID)
		providerRetryAfterHeader(c, result.FinalError)
		passThroughShouldRetry(c, result.FinalError)
		noteUpstreamRejection(c, result.FinalError)
		c.JSON(statusCode, openAIErrorBody(result.FinalError))
		return
	}

	resp, ok := result.Response.(*domain.OpenAIResponse)
	if !ok || resp == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": map[string]string{"message": "unexpected response type"}})
		return
	}
	route := result.Route

	// The client is answered in the name it asked for: the model of the
	// response is the one it requested, not the upstream's own name for what
	// served it — a deployment name, a snapshot, another vendor's. Messages
	// and the translated Responses path answer that way; the chat wire handed
	// on the upstream's, and a client that tells models apart by it (a
	// tokenizer, a price table, a feature flag) did not recognize the answer.
	resp.Model = req.Model

	respBody, err := json.Marshal(resp)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": map[string]string{"message": "failed to marshal response"}})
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
		// Join checkable fragments (per-choice content, reasoning, tool-call
		// arguments) with offsets so span masks apply in place.
		var joined strings.Builder
		type fragTarget struct {
			choice  int
			toolIdx int // -1 = message content / reasoning
			kind    int // 0=content, 1=tool arguments, 2=reasoning, 3=refusal
			start   int
			end     int
		}
		var targets []fragTarget
		for ci := range resp.Choices {
			msg := &resp.Choices[ci].Message
			if text := domain.ContentText(msg.Content); text != "" {
				if joined.Len() > 0 {
					joined.WriteString("\n")
				}
				s := joined.Len()
				joined.WriteString(text)
				targets = append(targets, fragTarget{choice: ci, toolIdx: -1, kind: 0, start: s, end: joined.Len()})
			}
			if msg.ReasoningContent != "" {
				if joined.Len() > 0 {
					joined.WriteString("\n")
				}
				s := joined.Len()
				joined.WriteString(msg.ReasoningContent)
				targets = append(targets, fragTarget{choice: ci, toolIdx: -1, kind: 2, start: s, end: joined.Len()})
			}
			if msg.Refusal != "" {
				// A refusal is the model's writing too, in a field of its own.
				if joined.Len() > 0 {
					joined.WriteString("\n")
				}
				s := joined.Len()
				joined.WriteString(msg.Refusal)
				targets = append(targets, fragTarget{choice: ci, toolIdx: -1, kind: 3, start: s, end: joined.Len()})
			}
			for ti := range msg.ToolCalls {
				args := msg.ToolCalls[ti].Function.Arguments
				if args == "" {
					continue
				}
				// Canonical form: JSON escapes decoded for detection (the
				// tool itself decodes them when parsing arguments).
				canonical := canonicalArgsJSON(args)
				if joined.Len() > 0 {
					joined.WriteString("\n")
				}
				s := joined.Len()
				joined.WriteString(canonical)
				targets = append(targets, fragTarget{choice: ci, toolIdx: ti, kind: 1, start: s, end: joined.Len()})
			}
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
				Prompt:    extractLastOpenAIUserMessage(req.Messages),
			})
			if grErr != nil {
				if h.guardrailSvc.IsFailOpen() {
					slog.Warn("guardrail: response check failed, fail-open", "error", grErr)
				} else {
					slog.Error("guardrail: response check failed", "error", grErr)
					h.refuseNonStream(c, req, route, result, resp, start, sessionID, totalRetries, guardrailUnavailable())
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
					h.refuseNonStream(c, req, route, result, resp, start, sessionID, totalRetries, blockedByGuardrail(grResult.RuleName))
					return
				}
				if grResult.Action == "review" {
					// 拦截待人工复核：不放行内容；复核结论仅关闭审计闭环。
					h.refuseNonStream(c, req, route, result, resp, start, sessionID, totalRetries, pendingGuardrailReview(grResult.RuleName))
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
					for _, t := range targets {
						masked := maskJoinedRange(respText, grResult.MaskedSpans, t.start, t.end)
						if masked == nil {
							continue
						}
						msg := &resp.Choices[t.choice].Message
						switch t.kind {
						case 0:
							msg.Content = *masked
						case 2:
							msg.ReasoningContent = *masked
						case 3:
							msg.Refusal = *masked
						case 1:
							if !json.Valid([]byte(*masked)) {
								// Masked tool arguments no longer valid JSON —
								// refuse to emit unmasked arguments.
								h.refuseNonStream(c, req, route, result, resp, start, sessionID, totalRetries, blockedByGuardrail(grResult.RuleName))
								return
							}
							msg.ToolCalls[t.toolIdx].Function.Arguments = *masked
						}
					}
					respBody, _ = json.Marshal(resp)
				} else if grResult.MaskedContent != "" {
					// Legacy whole-string mask cannot be mapped back to fields
					// without collapsing structure (and leaving tool arguments
					// unmasked). Refuse to emit: controlled rejection.
					slog.Warn("guardrail: response mask without spans cannot be applied field-safely, blocking", "rule", grResult.RuleName)
					h.refuseNonStream(c, req, route, result, resp, start, sessionID, totalRetries, blockedByGuardrail(grResult.RuleName))
					return
				}
			} else if grResult != nil && grResult.Action == "log" {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grResult.RuleName)
			}
		}
	}
	setFallbackHeaders(c, route.ProviderModel, result.FallbackCount)
	// Kept for a replay before the answer is written, not after: between the
	// two the process could go down with the answer delivered and nothing
	// remembered of it, and the client's retry of the same key ran the
	// request — and paid for it — a second time.
	if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
		_ = h.idemCache.SetWithBinding(c.Request.Context(), apiKeyID, idemKey, &service.CachedResponse{
			StatusCode: http.StatusOK,
			Body:       respBody,
		}, service.IdemBinding{
			Endpoint:     "/v1/chat/completions",
			Fingerprint:  idemOpenAIBodyFingerprint(req),
			ExecProvider: route.Provider.Name(),
			ExecModel:    route.ProviderModel,
		})
	}
	c.Header("Content-Type", "application/json")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(respBody) // the client is gone if this fails; usage is still settled below

	u := h.settleNonStreamUsage(c, req, route, resp)

	latency := time.Since(start).Milliseconds()
	pn := route.Provider.Name()
	c.Set("provider", pn)
	c.Set("usage_logged", true)
	entry := &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "openai",
		ModelRequested:             req.Model,
		ModelUsed:                  route.ProviderModel,
		ProviderID:                 route.ProviderRow.ID,
		ProviderAccountID:          route.AccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                route.AffinityHit,
		APIKeyID:                   apiKeyID,
		TeamID:                     teamID,
		OrgID:                      orgID,
		InputTokens:                u.inputTokens,
		OutputTokens:               u.outputTokens,
		InputPrice:                 route.InputPrice,
		OutputPrice:                route.OutputPrice,
		PricingDetail:              datatypes.JSON(route.PricingDetail(u.inputTokens)),
		StatusCode:                 http.StatusOK,
		LatencyMs:                  latency,
		// M0: strips audit rides the attempts timeline even on success.
		Attempts:                 attemptsJSON(result.Attempts),
		FallbackCount:            result.FallbackCount,
		RetryCount:               totalRetries,
		ReasoningTokens:          u.reasoningTokens,
		CacheReadTokens:          u.cacheRead,
		CacheCreationTokens:      u.cacheCreation,
		CacheCreation1hTokens:    u.cacheCreation1h,
		EngineCacheCreatedTokens: u.engineCacheCreated,
		ServiceTier:              u.serviceTier,
		CacheDiscount:            costPtr(u.discount()),
		PrecomputedCost:          u.cost(),
		PricingInputs:            u.pricingInputs(),
		SessionID:                sessionID,
		TemplateID:               templateID,
		PriceMultiplier:          priceMult,
		TokensEstimated:          u.estimated(),
	}
	submitAttributedUsage(h.usageSvc, c, entry, func() {
		if h.latencySvc != nil {
			h.latencySvc.RecordLatency(context.Background(), pn, latency)
		}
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
			entry.UserMessage = truncateContent(extractLastOpenAIUserMessage(req.Messages))
			if len(resp.Choices) > 0 {
				// The reply as the client reads it: the content, and a refusal
				// the model gave as a field of its own.
				msg := &resp.Choices[0].Message
				entry.ModelResponse = truncateContent(strings.TrimSpace(domain.ContentText(msg.Content) + "\n" + msg.Refusal))
			}
		}
		observeTools(h.toolObs, buildOpenAIToolObservation(toolsetInput{
			keyID:    apiKeyID,
			teamID:   teamID,
			orgID:    orgID,
			model:    route.ProviderModel,
			cacheHit: entry.CacheHit,
		}, req, resp))
		// Non-stream: PromptTokens is real upstream usage when the upstream
		// sent one; an estimate is never fed to calibration as the upstream's.
		// route is result.Route (the winning post-fallback route), so
		// route.ProviderModel is the actually-served model, same source as
		// ChatResult.ModelUsed on the Anthropic path.
		BuildContextAnalysisResult(contextAnalysisInput{
			openaiReq:      req,
			maxContext:     maxCtx,
			maxTokens:      maxOut,
			modelUsed:      route.ProviderModel,
			observeFn:      calibrationObserveOf(h.calibration),
			factorFn:       calibrationFactorOf(h.calibration),
			inputFromUpstr: u.inputTokens > 0 && !u.inputFromEstimate,
			inputTokens:    u.inputTokens,
		}).apply(entry)
	})
}

func (h *OpenAIHandler) handleStream(c *gin.Context, routes []*router.RouteResult, req *domain.OpenAIRequest, maxCtx *int, maxOut int, start time.Time, sessionID string) {
	orgID := c.GetInt64("org_id")
	templateID := readTemplateID(c)
	priceMult := readPriceMultiplier(c)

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
			c.JSON(http.StatusConflict, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": "idempotency key is currently in use by another request",
			}})
			c.Abort()
			return
		}
		defer releaseIdem()
	}

	// Caller (Handle) passes the ALREADY-EXPANDED (and, for effort-carrying
	// requests, already-FILTERED) chain — expanding again here would
	// double-expand fallback models.
	config := service.ResolveFallbackConfig(routes)
	engine := service.NewFallbackEngine(h.health, config)
	engine.SetClassifier(h.classifier)
	// The chain ends at the stream's first frame, not at its headers. Should
	// the wait for it run long, the response is committed as a 200 stream and
	// a keep-alive line goes out (see streamKeepAlive); a failure of the chain
	// is then told in-band instead of by status code.
	alive := newStreamKeepAlive(c, func(route *router.RouteResult) {
		setFallbackHeaders(c, route.ProviderModel, 0)
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		c.Status(http.StatusOK)
	})

	var totalRetries int
	// M0 audit: strip batches per attempt (same pattern as GatewayService).
	var stripBatches [][]upstream.ParamStrip
	result := engine.ExecuteStream(alive.ctx(), routes, func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		reqCopy := *req
		reqCopy.Model = route.ProviderModel
		// M3 §1.3 + G-R1 audit: envelope clone + overrides — mirror of the
		// non-stream closure above (and the GatewayService closures).
		reqCopy.Extensions = reqCopy.Extensions.Clone()
		service.ApplyRouteRequestOverrides(&reqCopy, route)
		reqCopy.Stream = true
		// The gateway always asks the upstream for usage: billing settles on
		// it, and an estimate is the fallback, not the plan. A client that said
		// include_usage:false gets its wish on what it is SENT (emitUsageChunk
		// below), not on what the gateway requests.
		reqCopy.StreamOptions = &domain.StreamOptions{IncludeUsage: true}
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		if h.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := service.AcquireDispatchGuard(ctx, h.guardRDB, pn, route.ProviderModel, service.GuardrailConfig{
					Concurrency: conc, RPM: rpm, OnExceed: service.BindGuardExceed(h.guardExceed, c.GetInt64("org_id"), pn, route.ProviderModel),
				})
				defer release()
			}
		}
		if h.activeTracker != nil {
			h.activeTracker.Incr(ctx, pn)
		}
		retryCfg := route.RetryConfig
		if len(routes) > 1 {
			retryCfg.NumRetries = 0
		}
		var streamCh <-chan domain.SSEChunk
		var attemptStrips []upstream.ParamStrip
		rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
			attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
			attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
			attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
			attemptCtx = upstream.WithStripSink(attemptCtx, &attemptStrips)
			var callErr error
			streamCh, callErr = route.Provider.StreamChat(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
			return callErr
		})
		stripBatches = append(stripBatches, attemptStrips)
		totalRetries += rr.RetriesUsed
		if h.activeTracker != nil {
			h.activeTracker.Decr(context.Background(), pn)
		}
		if h.guardRDB != nil {
			service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, rr.Err)
		}
		if rr.Err != nil {
			return nil, rr.Err
		}
		return streamCh, nil
	})
	service.AttachStripsToAttempts(result.Attempts, stripBatches)

	if result.FinalError != nil {
		logChainFailure("all stream providers failed", result.FinalError, "model", req.Model, "attempts", len(result.Attempts))
		statusCode := mapProviderErrorStatus(result.FinalError)
		h.logFailure(c, req.Model, statusCode, start, routes, result, totalRetries, sessionID)
		providerRetryAfterHeader(c, result.FinalError)
		passThroughShouldRetry(c, result.FinalError)
		noteUpstreamRejection(c, result.FinalError)
		if alive.Committed() {
			// A 200 stream is already out: the status can no longer say it.
			// The same error, as the event OpenAI clients read in a stream.
			writeStreamFailure(c.Writer, openAIErrorBody(result.FinalError))
			c.Writer.(http.Flusher).Flush()
			return
		}
		c.JSON(statusCode, openAIErrorBody(result.FinalError))
		return
	}

	ch := result.StreamCh
	route := result.Route
	if result.CancelStream != nil {
		defer result.CancelStream()
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		slog.Error("response writer does not support flushing")
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "streaming not supported"}})
		return
	}

	setFallbackHeaders(c, route.ProviderModel, result.FallbackCount)
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	alive.noteFallbackStream(route.ProviderModel, result.FallbackCount)

	var inputTokens, outputTokens int
	var reasoningTokens, cacheReadTokens, cacheCreationTokens, cacheCreation1hTokens, engineCacheCreated int
	var outputTally token.Tally
	var modelRespBuf strings.Builder
	var streamToolNames []string // tool names seen in streamed tool_calls deltas (toolset profiling)
	var gotDone bool
	var guardrailBlocked bool
	// clientGone: the client left, or a write to it failed (see streamEndOf).
	var clientGone bool
	var firstTokenAt time.Time
	// unreleasedOutput is an output estimate of a stream the loop never took
	// whole, counted over everything the upstream generated, released or not:
	// one the guardrail refused, or one that broke off while strict inspection
	// was still holding it (see takeWrapperAccounting).
	var unreleasedOutput int
	// streamWrapper is the output guardrail's wrapper over the upstream's
	// stream, when the guardrail is on. It sees every frame, whatever it then
	// does with them.
	var streamWrapper *guardrail.StreamGuardrailWrapper

	// consumeChunk folds one upstream chunk into the request's usage and output
	// accounting. Usage frames are merged field-wise so a trailing frame that
	// reports only completion_tokens can never erase the prompt and cache counts
	// of an earlier frame. Reasoning and tool-call arguments are output tokens
	// too: they count toward the estimate used when the upstream reported no
	// usage and toward first-token latency — the same rule the /v1/messages
	// path applies to thinking and tool_use deltas.
	//
	// The estimate is taken once, over everything the stream carried: the
	// characters of every delta are tallied and converted at the end. Estimating
	// each delta on its own rounds every short one down — an ASCII delta of
	// three characters or fewer is zero tokens — so a stream of short deltas
	// booked little or no output. First-token latency is therefore measured at
	// the first delta that carries any generated text, not at the first one
	// that estimates to a whole token.
	var accUsage *domain.OpenAIChunkUsage
	// consumeUsage folds one usage frame into the request's accounting.
	consumeUsage := func(u *domain.OpenAIChunkUsage) {
		if u == nil {
			return
		}
		accUsage = domain.MergeChunkUsage(accUsage, u)
		inputTokens = accUsage.PromptTokens
		outputTokens = accUsage.CompletionTokens
		if accUsage.CompletionTokensDetails != nil {
			reasoningTokens = accUsage.CompletionTokensDetails.ReasoningTokens
		}
		cacheReadTokens = accUsage.CacheReadTokens()
		cacheCreationTokens = accUsage.CacheCreationTokens
		cacheCreation1hTokens = accUsage.CacheCreation1hTokens()
		engineCacheCreated = accUsage.CreatedCacheTokens()
	}
	// streamServiceTier: the tier the chunks report the answer was served at.
	streamServiceTier := ""
	consumeChunk := func(chunk *domain.OpenAIChunk) {
		consumeUsage(chunk.Usage)
		if len(chunk.Choices) == 0 {
			return
		}
		delta := chunk.Choices[0].Delta
		if h.usageSvc.IsContentLogEnabled() && delta.Content != "" && modelRespBuf.Len() < maxResponseBuffer {
			modelRespBuf.WriteString(delta.Content)
		}
		if h.usageSvc.IsContentLogEnabled() && delta.Refusal != "" && modelRespBuf.Len() < maxResponseBuffer {
			modelRespBuf.WriteString(delta.Refusal)
		}
		// A refusal (a field of its own on the chat wire) is generated text too.
		generated := delta.Content != "" || delta.ReasoningContent != "" || delta.Refusal != ""
		for _, tc := range delta.ToolCalls {
			outputTally.Add(tc.Function.Name)
			outputTally.Add(tc.Function.Arguments)
			generated = generated || tc.Function.Name != "" || tc.Function.Arguments != ""
		}
		outputTally.Add(delta.Content)
		outputTally.Add(delta.ReasoningContent)
		outputTally.Add(delta.Refusal)
		if chunk.ServiceTier != "" {
			streamServiceTier = chunk.ServiceTier
		}
		if generated && firstTokenAt.IsZero() {
			firstTokenAt = time.Now()
		}
		streamToolNames = append(streamToolNames, streamToolCallNames(delta)...)
	}
	// takeWrapperAccounting books what the output guardrail's wrapper saw and
	// the loop never took. Under strict inspection the wrapper holds every
	// frame back until one check at the end, and a stream that broke off
	// first — the client left, the upstream cut it — never gets there: the
	// frames are dropped, the usage frame among them (it is the upstream's
	// last). The upstream generated and billed that output all the same, and
	// reported what it could: both are on the wrapper, and the turn is booked
	// on them — the reported usage first, an estimate of everything the
	// stream carried otherwise.
	takeWrapperAccounting := func() {
		if streamWrapper == nil {
			return
		}
		consumeUsage(streamWrapper.Usage())
		unreleasedOutput = max(unreleasedOutput, streamWrapper.OutputEstimate())
	}

	// A usage-only chunk (no choices) reaches the client only when it asked
	// for one. A client that sent no stream_options keeps receiving it, as it
	// always has; one that said include_usage:false does not — the gateway
	// requested the usage for its own accounting, see the closure above.
	emitUsageChunk := req.StreamOptions == nil || req.StreamOptions.IncludeUsage
	usageOnly := func(chunk *domain.OpenAIChunk) bool {
		return chunk.Usage != nil && len(chunk.Choices) == 0
	}

	// C6-closure: every exit path must publish token usage so ReportTokens can
	// reconcile the TPM reservation made by TPMLimit. Early returns below
	// (guardrail block, SSE write failure, client disconnect) used to skip
	// c.Set("input_tokens"/"output_tokens"), leaving the reservation permanently
	// consumed — sustained guardrail hits / disconnects would drain TPM quota
	// (DoS). The normal completion path sets these inline first; this defer only
	// backfills the early-return cases.
	defer func() {
		if _, ok := c.Get("input_tokens"); ok {
			return
		}
		takeWrapperAccounting()
		it, ot := inputTokens, outputTokens
		if ot == 0 {
			ot = max(outputTally.Estimate(), unreleasedOutput)
		}
		if it == 0 && req.Messages != nil {
			it = estimateOpenAIInputTokens(req)
		}
		route.Reprice(it)
		c.Set("input_tokens", it)
		c.Set("output_tokens", ot)
		c.Set("input_price", route.InputPrice)
		c.Set("output_price", route.OutputPrice)
	}()

	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}

	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() {
		streamWrapper = guardrail.NewStreamGuardrailWrapper(ch, h.guardrailSvc, req.Model, apiKeyID, teamID, orgID, c.Request.Context())
		streamWrapper.SetTurnPrompt(extractLastOpenAIUserMessage(req.Messages))
	gwLoop:
		for {
			sr := streamWrapper.Next(c.Request.Context())
			if sr.Done {
				break
			}
			if sr.Blocked != nil {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", sr.Blocked.RuleName)
				// The guardrail refuses the answer, not what it cost: the
				// upstream generated the whole response before the verdict
				// (strict) or everything up to it (window), and in strict mode
				// its usage frame was buffered with the content now discarded.
				// Book what it generated as on any delivered stream.
				takeWrapperAccounting()
				if sr.Blocked.Action == "mask" && sr.Blocked.MaskedContent != "" {
					maskData, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{"content": sr.Blocked.MaskedContent},
						}},
					})
					if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", maskData); err != nil {
						clientGone = true
						break gwLoop
					}
					flusher.Flush()
					continue
				}
				errData, _ := json.Marshal(map[string]any{
					"error": map[string]string{"type": "guardrail_blocked", "message": "blocked by guardrail"},
				})
				if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", errData); err != nil {
					clientGone = true
					break gwLoop
				}
				fmt.Fprintln(c.Writer, "data: [DONE]")
				fmt.Fprintln(c.Writer)
				flusher.Flush()
				// Upstream tokens were already consumed — fall through to the
				// post-loop submitUsage so the request is recorded.
				guardrailBlocked = true
				break gwLoop
			}
			chunk := sr.Chunk
			if chunk.Done {
				gotDone = true
				fmt.Fprintln(c.Writer, "data: [DONE]")
				fmt.Fprintln(c.Writer)
				flusher.Flush()
				break
			}
			if chunk.Chunk == nil {
				continue
			}
			if usageOnly(chunk.Chunk) && !emitUsageChunk {
				consumeChunk(chunk.Chunk)
				continue
			}
			// Every frame carries the name the client asked for, as the
			// non-stream response does (see resp.Model above).
			chunk.Chunk.Model = req.Model
			data, err := json.Marshal(chunk.Chunk)
			if err != nil {
				slog.Warn("marshal stream chunk failed", "error", err)
				continue
			}
			if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", data); err != nil {
				if middleware.StreamStoppedByGate(c) {
					// The route's output gate refused this frame (incremental
					// inspection): the upstream generated it all the same, so
					// it counts toward the output estimate — as a frame the
					// wrapper's own guard refused does.
					consumeChunk(chunk.Chunk)
				}
				clientGone = true
				break gwLoop
			}
			flusher.Flush()
			consumeChunk(chunk.Chunk)
		}
	} else {
		streamCtx := c.Request.Context()
	streamLoop:
		for chunk := range ch {
			select {
			case <-streamCtx.Done():
				// Client disconnected — drain remaining chunks in the background so
				// the upstream producer doesn't block, then fall through to the
				// post-loop reconciliation. We must NOT return here: doing so skips
				// c.Set("input_tokens"/"output_tokens") and submitUsage, which leaves
				// the TPM reservation unreconciled (ReportTokens sees total=0 and
				// bails out) — sustained disconnects would drain the TPM quota (DoS).
				go func() {
					drainCtx, drainCancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer drainCancel()
					for {
						select {
						case _, ok := <-ch:
							if !ok {
								return
							}
						case <-drainCtx.Done():
							return
						}
					}
				}()
				clientGone = true
				break streamLoop
			default:
			}
			if chunk.Done {
				gotDone = true
				fmt.Fprintln(c.Writer, "data: [DONE]")
				fmt.Fprintln(c.Writer)
				flusher.Flush()
				break
			}

			if chunk.Chunk == nil {
				continue
			}
			if usageOnly(chunk.Chunk) && !emitUsageChunk {
				consumeChunk(chunk.Chunk)
				continue
			}

			// Every frame carries the name the client asked for, as the
			// non-stream response does (see resp.Model above).
			chunk.Chunk.Model = req.Model
			data, err := json.Marshal(chunk.Chunk)
			if err != nil {
				slog.Warn("marshal stream chunk failed", "error", err)
				continue
			}
			if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", data); err != nil {
				clientGone = true
				break streamLoop
			}
			flusher.Flush()
			consumeChunk(chunk.Chunk)
		}
	}

	takeWrapperAccounting()

	// A stream the route's output gate stopped (incremental inspection) comes
	// out of the loop as a write that failed and a cancelled request: the gate
	// already answered the client with its refusal and [DONE].
	gateStopped := middleware.StreamStoppedByGate(c)

	// Graceful degradation: if provider disconnected mid-stream, emit a structured
	// stream_interrupted event so clients can tell a truncation from a clean finish,
	// then terminate with [DONE]. (guardrailBlocked and the gate already sent
	// their own [DONE].)
	if !gotDone && !guardrailBlocked && !gateStopped {
		slog.Warn("stream disconnected mid-stream, sending graceful end",
			"provider", route.Provider.Name(),
			"output_tokens", outputTokens)
		writeStreamInterrupted(c.Writer)
		fmt.Fprintln(c.Writer, "data: [DONE]")
		fmt.Fprintln(c.Writer)
		flusher.Flush()
	}

	// A client that left without the loops noticing — the guardrail loop reads
	// the stream without a context check of its own — still ended the stream. A
	// stream that reached [DONE] completed, though the client closed the
	// connection on seeing it.
	clientGone = clientGone || (!gotDone && c.Request.Context().Err() != nil)

	// Fallback to estimation if provider didn't return usage
	outputEstimated := false
	if outputTokens == 0 {
		outputTokens = max(outputTally.Estimate(), unreleasedOutput)
		outputEstimated = true
	}
	// Fallback input token estimation when provider didn't send usage in stream
	inputFromEstimate := false
	if inputTokens == 0 && req.Messages != nil {
		inputTokens = estimateOpenAIInputTokens(req)
		inputFromEstimate = true
	}

	route.Reprice(inputTokens)
	c.Set("input_tokens", inputTokens)
	c.Set("output_tokens", outputTokens)
	c.Set("input_price", route.InputPrice)
	c.Set("output_price", route.OutputPrice)
	c.Set("cache_read_tokens", cacheReadTokens)
	c.Set("cache_creation_tokens", cacheCreationTokens)
	c.Set("cache_creation_1h_tokens", cacheCreation1hTokens)

	// Prompt-cache pricing, same rule as the non-stream path.
	cachePricing := service.CachePricingOf(service.DefaultCachePricing("openai"), route.ExtraConfig)
	cc := cachePricing.CostWithTTL(
		inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens, cacheCreation1hTokens, route.InputPrice, route.OutputPrice)
	served := servedTier(streamServiceTier, req)
	tierMult := service.TierMultiplier(service.ParseResponsesPricing(route.ExtraConfig), served)
	c.Set("cost", cc.Cost*tierMult)

	latency := time.Since(start).Milliseconds()
	pn := route.Provider.Name()
	c.Set("provider", pn)
	c.Set("usage_logged", true)
	settlePlanAccount(c, route, inputTokens+outputTokens)
	entry := &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "openai",
		ModelRequested:             req.Model,
		ModelUsed:                  route.ProviderModel,
		ProviderID:                 route.ProviderRow.ID,
		ProviderAccountID:          route.AccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                route.AffinityHit,
		APIKeyID:                   apiKeyID,
		TeamID:                     teamID,
		OrgID:                      orgID,
		InputTokens:                inputTokens,
		OutputTokens:               outputTokens,
		InputPrice:                 route.InputPrice,
		OutputPrice:                route.OutputPrice,
		PricingDetail:              datatypes.JSON(route.PricingDetail(inputTokens)),
		StatusCode:                 http.StatusOK,
		LatencyMs:                  latency,
		FirstTokenMs:               firstTokenMsValue(start, firstTokenAt),
		// M0: strips audit rides the attempts timeline even on success.
		Attempts:                 attemptsJSON(result.Attempts),
		FallbackCount:            result.FallbackCount,
		RetryCount:               totalRetries,
		ReasoningTokens:          reasoningTokens,
		CacheReadTokens:          cacheReadTokens,
		CacheCreationTokens:      cacheCreationTokens,
		CacheCreation1hTokens:    cacheCreation1hTokens,
		EngineCacheCreatedTokens: engineCacheCreated,
		ServiceTier:              served,
		CacheDiscount:            costPtr(cc.Discount * tierMult),
		PrecomputedCost:          cc.Cost * tierMult,
		PricingInputs:            service.TokenPricingInputs(cachePricing, tierMult),
		SessionID:                sessionID,
		TemplateID:               templateID,
		PriceMultiplier:          priceMult,
		StreamEnd:                streamEndOf(gotDone, guardrailBlocked || gateStopped, clientGone),
		TokensEstimated:          inputFromEstimate || outputEstimated,
	}
	submitAttributedUsage(h.usageSvc, c, entry, func() {
		if h.latencySvc != nil {
			h.latencySvc.RecordLatency(context.Background(), pn, latency)
		}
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
			entry.UserMessage = truncateContent(extractLastOpenAIUserMessage(req.Messages))
			entry.ModelResponse = truncateContent(modelRespBuf.String())
		}
		observeTools(h.toolObs, buildOpenAIToolObservation(toolsetInput{
			keyID:    apiKeyID,
			teamID:   teamID,
			orgID:    orgID,
			model:    route.ProviderModel,
			cacheHit: entry.CacheHit,
			invoked:  streamToolNames,
		}, req, nil))
		// Stream: inputTokens may have been replaced by an estimate above when the
		// provider sent no usage — only calibrate on the real upstream value.
		// route is result.Route (the winning post-fallback route), so
		// route.ProviderModel is the actually-served model, same source as
		// StreamResult.ModelUsed on the Anthropic path.
		BuildContextAnalysisResult(contextAnalysisInput{
			openaiReq:      req,
			maxContext:     maxCtx,
			maxTokens:      maxOut,
			modelUsed:      route.ProviderModel,
			observeFn:      calibrationObserveOf(h.calibration),
			factorFn:       calibrationFactorOf(h.calibration),
			inputFromUpstr: inputTokens > 0 && !inputFromEstimate,
			inputTokens:    inputTokens,
		}).apply(entry)
	})
}
func extractReasoningTokens(d *domain.CompletionTokensDetails) int {
	if d != nil {
		return d.ReasoningTokens
	}
	return 0
}

func firstTokenMsValue(start time.Time, firstTokenAt time.Time) int64 {
	if firstTokenAt.IsZero() {
		return 0
	}
	return firstTokenAt.Sub(start).Milliseconds()
}
