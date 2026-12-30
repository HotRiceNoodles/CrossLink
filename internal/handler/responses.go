package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/translator"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/datatypes"
)

const maxResponsesBody = 10 * 1024 * 1024 // 10MB

// maxResponsesReadback caps the upstream non-stream Responses readback (U-31).
// Oversized bodies are an error, never a truncated success.
const maxResponsesReadback = 50 << 20 // 50MB — matches the provider layer cap

// responsesRawResult carries 3A raw passthrough bytes + status.
type responsesRawResult struct {
	raw    []byte
	status int
}

// ResponsesHandler serves /v1/responses. 3A (raw passthrough) for providers that
// set ExtraConfig supports_responses:true AND implement ResponsesProvider; 3B
// (translate to internal OpenAI) for all others.
type ResponsesHandler struct {
	resolver      *router.Resolver
	health        *provider.HealthTracker
	usageSvc      *service.UsageService
	latencySvc    *service.LatencyService
	session       *router.SessionAffinity
	activeTracker service.ProviderLoadTracker
	idemCache     *service.IdempotencyCache
	budget        *provider.RetryBudget
	guardRDB      *redis.Client               // P3a per-(provider,model) guardrails; nil = disabled
	guardExceed   service.GuardExceedHook     // told when a dispatch pushes a cap over; nil = count-only
	guardrailSvc  *guardrail.GuardrailService // Agent Shield content guardrail; nil = disabled
	toolObs       domain.ToolObserver         // agent toolset profiling seam (Pro overlay); nil = disabled
	budgetSvc     *service.BudgetService      // G-R3: M5 ceiling reservation; nil = disabled
	classifier    *service.ErrorClassifier    // upstream errors: the route's fault or the request's; nil = legacy reading
	calibration   *service.CalibrationService // token-estimate calibration for the context analysis; nil = the estimate is not corrected
}

// SetClassifier injects the error classifier used by the fallback engines this
// handler creates. Without it an upstream's deterministic failure (dead
// credential, unknown model) reads as transient and the chain stops there.
func (h *ResponsesHandler) SetClassifier(c *service.ErrorClassifier) { h.classifier = c }

// SetBudgetSvc wires the M5 ceiling reservation (G-R3, coverage matrix).
func (h *ResponsesHandler) SetBudgetSvc(b *service.BudgetService) { h.budgetSvc = b }

// SetCalibration injects the token-estimation calibration service, as the
// chat and messages handlers get it: what a turn's real input tokens were
// against what the context analysis estimated.
func (h *ResponsesHandler) SetCalibration(c *service.CalibrationService) { h.calibration = c }

// newResponsesEngine builds the fallback engine of one dispatch, with the
// classifier the handler was given.
func (h *ResponsesHandler) newResponsesEngine(routes []*router.RouteResult) *service.FallbackEngine {
	engine := service.NewFallbackEngine(h.health, service.ResolveFallbackConfig(routes))
	engine.SetClassifier(h.classifier)
	return engine
}

// SetGuardRDB injects the Redis client for P3a per-(provider,model) guardrails.
func (h *ResponsesHandler) SetGuardRDB(rdb *redis.Client) { h.guardRDB = rdb }

// SetGuardrailSvc injects the content guardrail service (Agent Shield).
func (h *ResponsesHandler) SetGuardrailSvc(svc *guardrail.GuardrailService) { h.guardrailSvc = svc }

// SetToolObserver injects the agent toolset profiling observer (commercial
// overlay; mirrors the chat/messages handlers). nil = observation disabled.
func (h *ResponsesHandler) SetToolObserver(o domain.ToolObserver) { h.toolObs = o }

// SetGuardExceed injects the hook told when a dispatch pushes a
// per-(provider, model) concurrency or RPM cap over its limit (dim is "conc"
// or "rpm"). The handler only knows the hook: the edition that alerts on
// exceedances installs one, nil (Community) leaves the counters count-only.
func (h *ResponsesHandler) SetGuardExceed(fn service.GuardExceedHook) {
	h.guardExceed = fn
}

func NewResponsesHandler(resolver *router.Resolver, usageSvc *service.UsageService, latencySvc *service.LatencyService, session *router.SessionAffinity, activeTracker service.ProviderLoadTracker, idemCache *service.IdempotencyCache, budget *provider.RetryBudget) *ResponsesHandler {
	h := &ResponsesHandler{
		resolver:      resolver,
		usageSvc:      usageSvc,
		latencySvc:    latencySvc,
		session:       session,
		activeTracker: activeTracker,
		idemCache:     idemCache,
		budget:        budget,
	}
	if resolver != nil {
		h.health = resolver.Health()
	}
	return h
}

// routeSupportsResponses: 3A requires BOTH the config flag and the interface.
func routeSupportsResponses(r *router.RouteResult) bool {
	if !translator.SupportsResponses(r.ExtraConfig) {
		return false
	}
	_, ok := r.Provider.(provider.ResponsesProvider)
	return ok
}

// responsesResolveErrCode maps a Resolve failure to the Responses-API error
// code: a model that exists but is temporarily unroutable (all circuits open)
// is an unavailable condition, not a client not_found.
func responsesResolveErrCode(err error) string {
	if errors.Is(err, router.ErrNoActiveProvider) {
		return "model_unavailable"
	}
	return "not_found"
}

func (h *ResponsesHandler) HandleResponses(c *gin.Context) {
	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, maxResponsesBody))
	if err != nil {
		responsesError(c, http.StatusBadRequest, "invalid_request_error", "failed to read body", "")
		return
	}

	var req domain.ResponsesRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		responsesError(c, http.StatusBadRequest, "invalid_request_error", "invalid json", "")
		return
	}
	// C6-closure (responses): /v1/responses is not in the TPM non-token exemption
	// list, so TPMLimit reserves tokens for it before this handler runs. Early
	// returns below (validation, no route, all providers failed, raw passthrough
	// that doesn't parse usage) used to skip c.Set("input_tokens"/"output_tokens"),
	// leaving the reservation permanently consumed — under upstream outage + client
	// retries this drains TPM quota. Success paths set usage inline first; this
	// defer only backfills early returns with an input estimate so ReportTokens
	// reconciles instead of bailing on total=0.
	//
	// The estimate is a TPM bookkeeping figure, NOT a measured usage: no ledger
	// row carries it. It must therefore not be priced either — pinning cost to 0
	// keeps ReportBudgetUsage on the same number as the usage row (a failed
	// request settles 0 and only refunds its reservation) instead of charging
	// the budget an estimate the ledger never saw. A successful turn the
	// upstream reported no usage for is another matter: logSuccess estimates
	// it, prices it and writes the row before this runs. A cost a success path
	// already published is left untouched.
	defer func() {
		if _, ok := c.Get("input_tokens"); ok {
			return
		}
		est := token.Estimate(string(req.Input)) + token.Estimate(req.Instructions)
		if est <= 0 {
			est = 1 // non-zero so ReportTokens reconciles rather than bails on total=0
		}
		c.Set("input_tokens", est)
		c.Set("output_tokens", 0)
		if _, ok := c.Get("cost"); !ok {
			c.Set("cost", 0.0)
		}
	}()
	if req.Model == "" {
		responsesError(c, http.StatusBadRequest, "invalid_request_error", "model is required", "model")
		return
	}
	// The upstream's usage is what gets billed. For the rare 2xx answer that
	// reports none, logSuccess falls back to these: the input estimate and a
	// tally of the text the lanes see the upstream produce.
	inputEstimate := token.Estimate(string(req.Input)) + token.Estimate(req.Instructions)
	c.Set(responsesInputEstimateKey, inputEstimate)
	c.Set(responsesOutputTallyKey, &token.Tally{})
	if responsesWantsBackground(rawBody) {
		h.refuseRequest(c, req.Model, http.StatusBadRequest, "request", responsesBackgroundUnsupported, "background")
		return
	}

	// Content log (parity with the chat/messages handlers): when it is on, the
	// usage row records the last user input and the reply text. The holder
	// rides the gin.Context; each lane fills it as the response flows.
	if h.usageSvc != nil && h.usageSvc.IsContentLogEnabled() {
		c.Set(responsesContentKey, &responsesContent{userInput: responsesLastUserInput(&req)})
	}

	start := time.Now()
	orgID := c.GetInt64("org_id")
	c.Set("model", req.Model)
	// Census of the top-level fields the request struct does not model.
	publishResponsesCarry(c, rawBody)

	// Idempotency: only for stateless turns (no previous_response_id).
	if req.PreviousResponseID == "" {
		if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
			var idemKeyID int64
			if key := middleware.GetAPIKeyFromContext(c); key != nil {
				idemKeyID = key.ID
			}
			// One API key's key space is shared across endpoints: an entry is
			// replayed only for the endpoint and the exact body it was written
			// for. Byte identity is the right test here because the passthrough
			// route forwards the body as it is; a mismatch is a definite
			// conflict — reply, never re-execute.
			idemFingerprint := idemBodyFingerprint(rawBody)
			cached, verdict, conflictReason := h.idemCache.GetVerified(c.Request.Context(), idemKeyID, idemKey, "/v1/responses", idemFingerprint)
			if verdict == service.IdemConflict {
				c.Set("skip_call_count", true) // zero upstream calls, zero new charges
				responsesError(c, http.StatusConflict, "idempotency_conflict", conflictReason, "")
				c.Abort()
				return
			}
			if verdict == service.IdemOK {
				// A replay does no upstream work, whatever the current
				// policy then says about the stored answer.
				c.Set("skip_call_count", true) // idempotent replay: no new upstream work
				// Recheck the replay without repeating the original operation.
				replayBody := append([]byte(nil), cached.Body...)
				if rej := h.applyResponsesOutputGuardrail(c, &req, &replayBody); rej != nil {
					// Nothing was generated for this replay, so there is
					// nothing to book either.
					_ = rej
					return
				}
				for k, v := range cached.Headers {
					c.Header(k, v)
				}
				c.Data(cached.StatusCode, "application/json", replayBody)
				return
			}
			// Concurrent-duplicate guard: claim the key so a second request
			// with the same key cannot also execute while this one is in
			// flight. Streams are never replay-cached; the claim only
			// prevents duplicate execution.
			releaseIdem, acquired := h.idemCache.TryAcquire(c.Request.Context(), idemKeyID, idemKey)
			if !acquired {
				c.Set("skip_call_count", true) // rejected before any upstream work
				responsesError(c, http.StatusConflict, "invalid_request_error",
					"idempotency key is currently in use by another request", "")
				c.Abort()
				return
			}
			defer releaseIdem()
		}
	}

	// Capability guard: an alias is served only by the endpoints of its own modality.
	if !guardCapabilityModality(c, h.resolver, h.usageSvc, "responses", req.Model, domain.ModalityText, func(c *gin.Context, msg string) {
		responsesError(c, http.StatusBadRequest, "invalid_request_error", msg, "model")
	}) {
		return
	}
	// A pricing rule's context tier is chosen at routing on this estimate and
	// re-checked at settlement with the tokens the upstream reports.
	c.Request = c.Request.WithContext(pricing.WithInputEstimate(c.Request.Context(), inputEstimate))
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		responsesError(c, resolveErrorStatus(err), responsesResolveErrCode(err), fmt.Sprintf("no available route for model: %s", req.Model), "")
		return
	}

	// A continuation goes back to the upstream that holds the stored state —
	// and is served only to the key the response was handed to. A session the
	// client names only pins routing.
	if req.PreviousResponseID != "" {
		allowed, provider := h.continuationOf(c.Request.Context(), c, req.PreviousResponseID)
		if !allowed {
			h.refuseContinuation(c, req.Model, req.PreviousResponseID)
			return
		}
		routes = router.PinProvider(routes, provider)
	} else {
		routes = router.ApplySessionAffinity(c.Request.Context(), apiKeyIDOf(c), c.GetHeader("X-Session-ID"), routes, h.session)
	}
	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)

	// P3 modality gate: responses is text-generation family.
	if kept, allBlocked := router.FilterRoutesByModality(routes, "text"); allBlocked {
		responsesError(c, http.StatusBadRequest, "invalid_request_error", service.ErrModalityMismatch.Error(), "model")
		return
	} else {
		routes = kept
	}

	// Stateful requests can only be served by 3A routes (state lives upstream).
	if req.PreviousResponseID != "" {
		var onlyA []*router.RouteResult
		for _, r := range routes {
			if routeSupportsResponses(r) {
				onlyA = append(onlyA, r)
			}
		}
		if len(onlyA) == 0 {
			h.refuseRequest(c, req.Model, http.StatusPreconditionFailed, "request",
				"this model does not support session continuation (previous_response_id); use a model with native responses support", "previous_response_id")
			return
		}
		routes = onlyA
	}

	// The passthrough route forwards these bytes as they are (the model aside,
	// which it replaces with the route's), while the gateway read them with
	// Go's decoder — which matches field names without regard to case and
	// lets a repeated field overwrite the earlier one. A field given twice,
	// or two spelled alike but for case, is one value to the gateway (which
	// authorizes and routes on the model, and reads the stream flag and the
	// previous response id) and possibly another to the upstream: such a body
	// is refused before anything is sent. The same goes for a field the
	// gateway reads under another spelling than the API's ("Store", "TOOLS"):
	// the upstream does not see the field the gateway did. A translation
	// rebuilds the body from what the gateway read and needs no such check.
	if routeListHasResponses(routes) {
		if issue, ambiguous := responsesFieldIssueOf(rawBody); ambiguous {
			why := "is given more than once (field names are not case-sensitive)"
			if issue.misspelled {
				why = "is not spelled as the API spells it (field names are not case-sensitive)"
			}
			h.refuseRequest(c, req.Model, http.StatusBadRequest, "request",
				fmt.Sprintf("field %q %s", issue.field, why), issue.field)
			return
		}
	}

	// What the request asks of the upstream's credential — built-in tools,
	// stored state, files, prompts and conversations of the operator's
	// account — is admitted here, after the body is known to read the same to
	// the gateway as to the upstream. The chain keeps the routes that can
	// carry it as written; when none can, the client is told why.
	kept, refusal := h.responsesAdmit(c, &req, rawBody, routes)
	if refusal != nil {
		h.refuseRequest(c, req.Model, http.StatusBadRequest, "admission", refusal.message, refusal.param)
		return
	}
	routes = kept
	// The primary route's context window, of the chain that will actually
	// run: the usage row's context analysis is written after the dispatch.
	c.Set(responsesMaxContextKey, routes[0].MaxContext)

	// G-R3 (coverage matrix): M5 ceiling reservation — the estimate covers the
	// MOST EXPENSIVE candidate of the FINAL execution set (already expanded,
	// modality-gated and, for stateful requests, 3A-partitioned), so a cheap
	// primary failing over to a pricier fallback can never descend into
	// uncovered budget territory. Same reserveBudgetCeilingExpanded the chat
	// handlers use; nil budgetSvc / no configured scopes = no-op.
	maxOut := 0
	if req.MaxOutputTokens != nil {
		maxOut = *req.MaxOutputTokens
	}
	if !reserveBudgetCeilingExpanded(c, h.budgetSvc, inputEstimate, maxOut, routes) {
		return
	}

	if req.Stream {
		h.handleStream(c, rawBody, &req, routes, start)
		return
	}
	h.handleNonStream(c, rawBody, &req, routes, start)
}

func (h *ResponsesHandler) handleNonStream(c *gin.Context, rawBody []byte, req *domain.ResponsesRequest, routes []*router.RouteResult, start time.Time) {
	carry := requestEnvelope(c)
	engine := h.newResponsesEngine(routes)

	var totalRetries int
	// G-R2: strip batches per attempt (same pattern as the GatewayService and
	// openai handler closures) — 3B adapter-side strips (e.g. anthropic new
	// version sampling) must reach the usage attempts timeline.
	var stripBatches [][]upstream.ParamStrip
	result := engine.ExecuteNonStream(c.Request.Context(), routes, func(ctx context.Context, route *router.RouteResult) (any, error) {
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		if h.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := service.AcquireDispatchGuard(ctx, h.guardRDB, pn, route.ProviderModel, service.GuardrailConfig{Concurrency: conc, RPM: rpm, OnExceed: service.BindGuardExceed(h.guardExceed, c.GetInt64("org_id"), pn, route.ProviderModel)})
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
		var resp any
		var attemptStrips []upstream.ParamStrip
		rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
			attemptCtx = upstream.WithProviderName(attemptCtx, pn)
			attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
			attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
			noteResponsesOutcomes(attemptCtx, carry, route)
			if routeSupportsResponses(route) {
				rp := route.Provider.(provider.ResponsesProvider)
				// 3A: the client's bytes as they came — with the model this
				// route serves in place of the one the client asked for, which
				// may be another name for it.
				body := translator.ResponsesBodyForUpstream(rawBody, req.Model, route.ProviderModel)
				rc, status, header, err := responsesUpstream(attemptCtx, rp, body, route.ProviderRow.APIKey)
				if err != nil {
					return err
				}
				defer func() { _ = rc.Close() }()
				// U-31: bounded readback. The inbound body is capped; the
				// upstream response must be too — an over-sized body is an
				// error, NEVER a silently truncated success (limit+1 detects
				// the cut).
				buf, err := io.ReadAll(io.LimitReader(rc, maxResponsesReadback+1))
				if err != nil {
					return err
				}
				if int64(len(buf)) > maxResponsesReadback {
					return fmt.Errorf("responses readback exceeds %d byte cap", maxResponsesReadback)
				}
				if status >= http.StatusBadRequest {
					// Not a success, whichever kind of refusal it is: a dead
					// credential, a missing model, an exhausted quota, a rate
					// limit, any 5xx — or a non-JSON page (a proxy's block
					// notice) — is a failure of THIS route, carrying the
					// upstream's code and param, so the engine gives it the
					// same retries, failover and health verdict as on every
					// other route; a verdict on the request itself travels as
					// the attempt's error too, so that the engine records
					// nothing for it, as it does everywhere else, instead of
					// booking it as the route's success.
					return refusalAsError(status, buf, header)
				}
				if pe := provider.ResponsesErrorInSuccessBody(buf, header); pe != nil {
					// A 2xx whose body is an error object rather than a response:
					// this route did not serve the request, on this lane as on
					// every other one. (A response object with status "failed"
					// is a response, and is relayed as it came.)
					return pe
				}
				resp = &responsesRawResult{raw: buf, status: status}
				return nil
			}
			// 3B: translate. oaiReq is fresh per attempt — no envelope-clone
			// hazard; G-R1: apply the route's model-level request_overrides
			// (admin injection works on this endpoint now; the inbound
			// dialect-param gate no-ops — responses admission is
			// design-excluded, no client envelope ever forms).
			oaiReq, err := translator.ResponsesToOpenAI(req)
			if err != nil {
				return err
			}
			oaiReq.Model = route.ProviderModel
			service.ApplyRouteRequestOverrides(oaiReq, route)
			attemptCtx = upstream.WithStripSink(attemptCtx, &attemptStrips)
			auditResponsesCarry(attemptCtx, carry, pn)
			oaiResp, err := route.Provider.Chat(attemptCtx, oaiReq, route.ProviderRow.APIKey)
			if err != nil {
				return err
			}
			resp = translator.OpenAIToResponses(oaiResp, req.Model)
			return nil
		})
		stripBatches = append(stripBatches, attemptStrips)
		totalRetries += rr.RetriesUsed
		if h.activeTracker != nil {
			h.activeTracker.Decr(context.Background(), pn)
		}
		if h.guardRDB != nil {
			service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, rr.Err)
		}
		return resp, rr.Err
	})
	service.AttachStripsToAttempts(result.Attempts, stripBatches)
	// G-R2 surfacing: the attempts timeline (with param strips) reaches the
	// usage row — read by logSuccess from the context (U-32 pattern).
	c.Set("responses_attempts", attemptsJSON(result.Attempts))

	if result.FinalError != nil {
		if refused, ok := responsesRefusalOf(result.FinalError); ok {
			// The upstream rejected this request in its own words: that answer
			// is the client's to see, once — not a success to book and not
			// something to replay from the idempotency cache. The engine filed
			// it as this attempt's failure and held it against no route, as it
			// does for every other verdict on the request.
			noteResponsesRawRejection(c, refused.err.StatusCode, refused.body)
			route := service.LastAttemptRoute(result, routes)
			h.relayResponsesRefusal(c, route, req, &responsesRawResult{raw: refused.body, status: refused.err.StatusCode},
				start, result.FallbackCount, totalRetries)
			return
		}
		noteResponsesRejection(c, result.FinalError)
		logChainFailure("responses: all providers failed", result.FinalError, "model", req.Model)
		h.fail(c, req.Model, start, routes, result, totalRetries)
		return
	}

	route := result.Route
	c.Set("provider", route.Provider.Name())
	// G3: set price so P1 RoutingStats computes cost (tokens set below by
	// setResponsesUsage*).
	c.Set("input_price", route.InputPrice)
	c.Set("output_price", route.OutputPrice)

	switch r := result.Response.(type) {
	case *responsesRawResult:
		// 3A: peek response.id — recorded as this key's, for a continuation —
		// then write raw bytes. The reasoning items' ids are recorded with it:
		// a later turn may send them back by id.
		h.noteIssuedResponse(c, peekResponseID(r.raw), route.Provider.Name())
		for _, id := range responsesIssuedItemIDs(r.raw) {
			h.noteIssuedResponse(c, id, route.Provider.Name())
		}
		setResponsesUsage(c, r.raw)
		// 方案 L1 audit: tier + requested from the request, executed from the
		// completed object's output items (read-only, types only).
		setResponsesBillingRequest(c, rawBody)
		setResponsesBillingOutput(c, r.raw)
		responsesOutputTallyOf(c).Add(responsesOutputTextFromRaw(r.raw))
		if rej := h.applyResponsesOutputGuardrail(c, req, &r.raw); rej != nil {
			h.logRefused(c, route, req, start, result.FallbackCount, totalRetries, *rej)
			return
		}
		responsesContentOf(c).noteReply(r.raw)
		// The answer names the model the client asked for, not the one the
		// upstream served it under (see responsesEventForClient). It is told so
		// before anything keeps a copy of it: the idempotency cache replays
		// what the client was given.
		r.raw = translator.ResponsesAnswerForClient(r.raw, req.Model)
		c.Data(r.status, "application/json", r.raw)
		if req.PreviousResponseID == "" {
			h.cacheForIdempotency(c, r.status, r.raw, rawBody)
		}
		h.observeResponsesRawTools(c, route, rawBody, r.raw) // toolset: 3A raw both sides
		h.logSuccess(c, route, req, start, result.FallbackCount, totalRetries)
	case *domain.ResponsesResponse:
		setResponsesUsageFromResponse(c, r)
		// 3B: the translation drops service_tier at the struct gate, so the
		// upstream never saw it — record no tier (a recorded one would bill a
		// tier the request did not get); requested tools are still observable
		// from the request body.
		setResponsesBillingTranslated(c, rawBody)
		if body, err := json.Marshal(r); err == nil {
			setResponsesBillingOutput(c, body)
		}
		body, err := json.Marshal(r)
		if err != nil {
			responsesError(c, http.StatusInternalServerError, "server_error", "failed to marshal response", "")
			return
		}
		// 3B synthesized ids are not upstream state; do not bind. r is
		// translator.OpenAIToResponses output — the upstream spoke
		// chat/completions and returned no response id — so r.ID was made here,
		// and binding it would send a follow-up's previous_response_id to an
		// upstream that never issued it. (The 3A passthrough and the stream
		// path bind real ids: noteIssuedResponse / noteResponsesDataEvent.)
		responsesOutputTallyOf(c).Add(responsesOutputTextFromRaw(body))
		if rej := h.applyResponsesOutputGuardrail(c, req, &body); rej != nil {
			h.logRefused(c, route, req, start, result.FallbackCount, totalRetries, *rej)
			return
		}
		responsesContentOf(c).noteReply(body)
		// Kept for a replay before the answer is written, not after: between
		// the two the process could go down with the answer delivered and
		// nothing remembered of it, and the client's retry of the same key ran
		// the request — and paid for it — a second time.
		if req.PreviousResponseID == "" {
			h.cacheForIdempotency(c, http.StatusOK, body, rawBody)
		}
		c.Data(http.StatusOK, "application/json", body)
		h.observeResponsesTranslatedTools(c, route, req, r) // toolset: 3B declared+invoked
		h.logSuccess(c, route, req, start, result.FallbackCount, totalRetries)
	default:
		responsesError(c, http.StatusBadGateway, "server_error", "unexpected response type", "")
	}
}

// applyResponsesOutputGuardrail runs the response-direction content check on a
// serialized Responses body. It rewrites *body in place for mask actions
// (field-level, JSON-validity guarded) and returns the refusal when the request
// was answered with a block error (nil otherwise).
func (h *ResponsesHandler) applyResponsesOutputGuardrail(c *gin.Context, req *domain.ResponsesRequest, body *[]byte) *guardrailRejection {
	if h.guardrailSvc == nil || !h.guardrailSvc.IsEnabled() {
		return nil
	}
	text := responsesOutputTextFromRaw(*body)
	if text == "" {
		return nil
	}
	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	orgID := c.GetInt64("org_id")

	grResult, grErr := h.guardrailSvc.Check(c.Request.Context(), &guardrail.CheckRequest{
		Content:   text,
		Direction: guardrail.DirectionResponse,
		Model:     req.Model,
		APIKeyID:  apiKeyID,
		TeamID:    teamID,
		OrgID:     orgID,
	})
	if grErr != nil {
		if h.guardrailSvc.IsFailOpen() {
			slog.Warn("guardrail: responses output check failed, fail-open", "error", grErr)
			return nil
		}
		slog.Error("guardrail: responses output check failed", "error", grErr)
		responsesError(c, http.StatusServiceUnavailable, "guardrail_error", "guardrail service unavailable", "")
		rej := guardrailUnavailable()
		return &rej
	}
	if grResult == nil {
		return nil
	}
	if grResult.Action == "log" && grResult.RuleName != "" {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", grResult.RuleName)
	}
	if grResult.Truncated {
		c.Set("guardrail_truncated", true)
	}
	if grResult.Blocked && grResult.Action != "mask" {
		responsesError(c, http.StatusBadRequest, "guardrail_blocked", "blocked by guardrail", "")
		rej := blockedByGuardrail(grResult.RuleName)
		return &rej
	}
	if grResult.Action != "mask" {
		return nil
	}
	c.Set("guardrail_triggered", true)
	c.Set("guardrail_rule", grResult.RuleName)
	if len(grResult.MaskedSpans) == 0 {
		// Whole-string mask cannot be applied field-safely on a structured
		// Responses body — refuse rather than leak.
		slog.Warn("guardrail: responses output mask without spans; blocking", "rule", grResult.RuleName)
		responsesError(c, http.StatusBadRequest, "guardrail_blocked", "blocked by guardrail", "")
		rej := blockedByGuardrail(grResult.RuleName)
		return &rej
	}
	masked, ok := maskResponsesBody(*body, grResult.MaskedSpans)
	if !ok {
		responsesError(c, http.StatusBadRequest, "guardrail_blocked", "blocked by guardrail", "")
		rej := blockedByGuardrail(grResult.RuleName)
		return &rej
	}
	*body = masked
	return nil
}

func rawJSONString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	return "", false
}

// cacheForIdempotency stores a successful stateless response for later
// X-Idempotency-Key replay, bound to this endpoint and the request body it
// answered (rawBody). No-op without a key or cache.
func (h *ResponsesHandler) cacheForIdempotency(c *gin.Context, status int, body, rawBody []byte) {
	idemKey := c.GetHeader("X-Idempotency-Key")
	if idemKey == "" || h.idemCache == nil {
		return
	}
	key := middleware.GetAPIKeyFromContext(c)
	if key == nil {
		return
	}
	_ = h.idemCache.SetWithBinding(c.Request.Context(), key.ID, idemKey, &service.CachedResponse{
		StatusCode: status,
		Body:       body,
	}, service.IdemBinding{
		Endpoint:    "/v1/responses",
		Fingerprint: idemBodyFingerprint(rawBody),
	})
}

func (h *ResponsesHandler) handleStream(c *gin.Context, rawBody []byte, req *domain.ResponsesRequest, routes []*router.RouteResult, start time.Time) {
	carry := requestEnvelope(c)
	// The passthrough's answer is to name this model, the client's (see
	// responsesEventForClient); the translated lane builds its events with it.
	c.Set(responsesClientModelKey, req.Model)
	// 方案 L1 stream: the declared tool types are stashed up front; executed
	// types arrive via the completed-event capture in streamRawWithPeek / the
	// 3B chunk translator path. The service tier is recorded only once a
	// passthrough route serves the request (setResponsesBillingTier below) —
	// a translation never carries it upstream.
	setResponsesBillingTranslated(c, rawBody)
	// Split routes: try 3A raw-passthrough first, then 3B translated streaming.
	var aRoutes, bRoutes []*router.RouteResult
	for _, r := range routes {
		if routeSupportsResponses(r) {
			aRoutes = append(aRoutes, r)
		} else {
			bRoutes = append(bRoutes, r)
		}
	}

	// 3A raw stream: connect-level fallback only (no mid-stream retry).
	passthroughEngine := h.newResponsesEngine(aRoutes)
	// What the passthrough routes that refused said, for the end of the loop.
	var routeFailure error // the route's own failure: a transport error, or a refusal that is not the client's
	// Every passthrough route that refused, for the usage row's timeline.
	var streamAttempts []service.FallbackAttempt
	noteResponsesStreamFailure := func(route *router.RouteResult, status int, err error) {
		streamAttempts = append(streamAttempts, service.FallbackAttempt{
			ProviderName:   route.Provider.Name(),
			ProviderModel:  route.ProviderModel,
			ErrorType:      provider.ClassifyError(err),
			Error:          err,
			UpstreamStatus: status,
		})
	}
	for _, route := range aRoutes {
		rp := route.Provider.(provider.ResponsesProvider)
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		var guardRelease func()
		if h.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				guardRelease = service.AcquireDispatchGuard(c.Request.Context(), h.guardRDB, pn, route.ProviderModel, service.GuardrailConfig{Concurrency: conc, RPM: rpm, OnExceed: service.BindGuardExceed(h.guardExceed, c.GetInt64("org_id"), pn, route.ProviderModel)})
			}
		}
		// The whole stream — the request and every byte after it — runs under
		// one time cap, as a translated stream does.
		streamCtx, cancelStream := responsesStreamContext(c.Request.Context())
		// Everything this attempt acquires is released on every way out of it:
		// by name on the paths below, and by the deferred call when a panic
		// unwinds past them. Left to the request's own end, a dispatch-guard
		// slot stayed taken, the idle watchdog and the tail timer stayed armed
		// and the upstream body stayed open; the keep-alive goroutine must be
		// gone before this context goes back to gin's pool and is handed to
		// another request.
		release := &attemptRelease{}
		defer release.run()
		release.add(guardRelease)
		release.add(cancelStream)
		ctx := upstream.WithProviderName(streamCtx, pn)
		noteResponsesOutcomes(ctx, carry, route)
		// The client's bytes as they came, with the model this route serves in
		// place of the one the client asked for.
		body := translator.ResponsesBodyForUpstream(rawBody, req.Model, route.ProviderModel)
		rc, status, header, err := responsesUpstream(ctx, rp, body, route.ProviderRow.APIKey)
		if err != nil {
			release.run()
			if h.guardRDB != nil {
				service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, err)
			}
			passthroughEngine.RecordRefusal(streamCtx, route, err)
			routeFailure = err
			noteResponsesStreamFailure(route, 0, err)
			slog.Warn("responses 3A stream connect failed", "provider", pn, "error", err)
			continue
		}
		release.add(func() { _ = rc.Close() })
		if status >= 400 {
			refused := readRefusedResponsesBody(rc)
			release.run()
			noteResponsesRawRejection(c, status, refused)
			refusal := provider.ErrorFromResponse(status, refused, header)
			// The upstream rejected the request itself: its answer is the
			// client's to see, once — here, before any byte went out, as on
			// the non-stream path. It is not passed on to another route (the
			// next node would judge the same request the same way, and a
			// translation would only drop what the upstream objected to),
			// and nothing is recorded against the route. A prompt over this
			// node's context window is not such a verdict: the next node may
			// well carry it, and the engine moves it on — so does the stream.
			if responsesRelaysRefusal(status, refused) && !provider.ContextLengthRejected(refusal) {
				fallbacks := len(streamAttempts) // the passthrough nodes that failed before this one
				noteResponsesStreamFailure(route, status, refusal)
				c.Set("responses_attempts", attemptsJSON(streamAttempts))
				h.relayResponsesRefusal(c, route, req, &responsesRawResult{raw: refused, status: status}, start, fallbacks, 0)
				return
			}
			if h.guardRDB != nil {
				service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, refusal)
			}
			// The same verdict the engine gives a refused connect: the route's
			// circuit, rate limit and plan-pool state see it.
			passthroughEngine.RecordRefusal(streamCtx, route, refusal)
			routeFailure = refusal
			noteResponsesStreamFailure(route, status, refusal)
			logChainFailure("responses 3A stream upstream error", refusal, "provider", pn, "status", status)
			continue
		}
		c.Set("provider", pn)
		c.Set("input_price", route.InputPrice)
		c.Set("output_price", route.OutputPrice)
		// This passthrough route serves the request: the upstream gets the body
		// as is, service tier included — record it.
		setResponsesBillingTier(c, rawBody)
		writeStreamHeader(c)
		// Peek the response.created event to bind session, then flush remaining
		// bytes verbatim. With Agent Shield active every line passes through the
		// content gate first (strict mode buffers until the final verdict). A
		// connected-but-silent upstream is cut by the idle watchdog, the same
		// one the translated lanes read through.
		source := io.Reader(rc)
		stopWatch := func() {}
		if idle := provider.StreamIdleTimeout(); idle > 0 {
			source, stopWatch = provider.WatchStreamIdle(rc, idle)
		}
		// The tail of a finished stream is bounded here as it is by the
		// provider's stream readers: armed when the terminal event goes by
		// (noteResponsesDataEvent), it closes the body once the window passes.
		tail := provider.NewStreamTail(rc)
		c.Set(responsesTailKey, tail)
		// The relay may sit waiting for the upstream's next line for as long as
		// that takes: keep the client's connection warm while it does.
		stopKeepAlive := keepRelayAlive(c)
		release.add(stopKeepAlive)
		release.add(tail.Stop)
		release.add(stopWatch)
		// Connected is not served on this lane any more than on the translated
		// ones: the stream is this route's only once it showed its first line.
		firstErr := responsesRelayFirstLine(&source, rc, c)
		switch {
		case errors.Is(firstErr, errResponsesClientGone):
			// The client left while the stream was still waiting for its first
			// line: nobody's failure, and nobody to move on for. Closed out as
			// any relay the client walked out of is.
			err = responsesRelayStopped(c.Request.Context().Err())
		case firstErr != nil:
			release.run()
			if h.guardRDB != nil {
				service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, firstErr)
			}
			// The verdict the engine gives a connected stream that never showed
			// a frame: the route's circuit sees it, and the chain moves on.
			passthroughEngine.RecordRefusal(streamCtx, route, firstErr)
			routeFailure = firstErr
			noteResponsesStreamFailure(route, 0, firstErr)
			slog.Warn("responses 3A stream showed no first event", "provider", pn, "error", firstErr)
			continue
		case h.guardrailSvc != nil && h.guardrailSvc.IsEnabled():
			var keyID, teamID int64
			if key := middleware.GetAPIKeyFromContext(c); key != nil {
				keyID = key.ID
				if key.TeamID != nil {
					teamID = *key.TeamID
				}
			}
			gate := newResponsesStreamGate(h.guardrailSvc, req.Model, keyID, teamID, c.GetInt64("org_id"), c.Request.Context())
			err = streamRawGuarded(c, source, h.session, pn, gate)
		default:
			err = streamRawWithPeek(c, source, h.session, pn)
		}
		release.run()
		// 共享审核已终止并取消此响应，不能把策略终止当作供应商故障再试下一路。
		if c.GetBool("guardrail_triggered") && c.Request.Context().Err() != nil {
			noteStreamEnd(c, model.StreamEndGuardrailStopped)
			h.logSuccess(c, route, req, start, 0, 0)
			return
		}
		// The response header is gone: whatever happened, this response is
		// the one the client has. A relay that stopped early is closed out
		// here — it never falls through to another route (a second stream
		// cannot be appended to a response whose first bytes are out).
		if err == nil {
			if h.guardRDB != nil {
				service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, nil)
			}
			// toolset: the raw SSE relay only reads terminal output items, so
			// the 3A stream observes declared tools plus those executed types.
			h.observeResponsesRawTools(c, route, rawBody, nil)
		} else {
			if h.guardRDB != nil {
				service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, err)
			}
			slog.Warn("responses 3A stream copy failed", "provider", pn, "error", err)
			responsesRelayEnd(c, err, streamCtx)
		}
		// The route's verdict is the stream's, not the connection's: a stream
		// that reached a terminal event proves the route, one that did not
		// counts against it (service.FallbackEngine.StreamSettled).
		passthroughEngine.StreamSettled(c.Request.Context(), route, c.GetBool(responsesRawTerminalKey))
		noteStreamEnd(c, rawStreamEnd(c, err))
		// The relay extracted the terminal event's usage (see
		// noteResponsesDataEvent); an upstream that never reached a terminal
		// event leaves it unset and logSuccess estimates the turn.
		h.logSuccess(c, route, req, start, 0, 0)
		return
	}

	// No passthrough route took the stream.
	if len(bRoutes) == 0 {
		err := routeFailure
		if err == nil {
			err = errResponsesNoStreamRoute
		}
		// The row names the route that failed last — not routes[0], which may
		// be one of the translated routes never reached — and carries every
		// refusal on its timeline.
		c.Set("responses_attempts", attemptsJSON(streamAttempts))
		h.fail(c, req.Model, start, routes, &service.FallbackResult{FinalError: err, Attempts: streamAttempts}, 0)
		return
	}
	// A passthrough attempt that failed mid-stream above may have recorded the
	// tier; the translation that serves instead never carried it upstream.
	setResponsesBillingTranslated(c, rawBody)
	engine := h.newResponsesEngine(bRoutes)
	builder := translator.NewResponsesStreamBuilder("", req.Model)
	// The chain ends at the stream's first frame, not at its headers. Should
	// the wait for it run long, the response is committed as a 200 stream and
	// a keep-alive line goes out (see streamKeepAlive); a failure of the chain
	// is then told in-band (see fail).
	alive := newStreamKeepAlive(c, func(*router.RouteResult) { writeStreamHeader(c) })

	// G-R2: strip batches for the 3B stream attempts (same pattern as the
	// openai handler's stream closures).
	var stripBatches [][]upstream.ParamStrip
	res := engine.ExecuteStream(alive.ctx(), bRoutes, func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		if h.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := service.AcquireDispatchGuard(ctx, h.guardRDB, pn, route.ProviderModel, service.GuardrailConfig{Concurrency: conc, RPM: rpm, OnExceed: service.BindGuardExceed(h.guardExceed, c.GetInt64("org_id"), pn, route.ProviderModel)})
				defer release()
			}
		}
		var attemptStrips []upstream.ParamStrip
		ctx = upstream.WithStripSink(ctx, &attemptStrips)
		noteResponsesOutcomes(ctx, carry, route)
		auditResponsesCarry(ctx, carry, pn)
		oaiReq, err := translator.ResponsesToOpenAI(req)
		if err != nil {
			return nil, err
		}
		oaiReq.Model = route.ProviderModel
		// G-R1: model-level request_overrides apply on the 3B stream path.
		service.ApplyRouteRequestOverrides(oaiReq, route)
		oaiReq.Stream = true
		// Without stream_options.include_usage an OpenAI-protocol upstream sends
		// no usage frame at all, and the stream would settle on zero tokens.
		if oaiReq.StreamOptions == nil {
			oaiReq.StreamOptions = &domain.StreamOptions{IncludeUsage: true}
		}
		ch, callErr := route.Provider.StreamChat(ctx, oaiReq, route.ProviderRow.APIKey)
		if h.guardRDB != nil {
			service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, callErr)
		}
		stripBatches = append(stripBatches, attemptStrips)
		return ch, callErr
	})
	service.AttachStripsToAttempts(res.Attempts, stripBatches)
	// The passthrough routes that refused come first on the timeline: the
	// translated routes were reached only after them.
	res.Attempts = append(append([]service.FallbackAttempt{}, streamAttempts...), res.Attempts...)
	c.Set("responses_attempts", attemptsJSON(res.Attempts))
	if res.FinalError != nil {
		noteResponsesRejection(c, res.FinalError)
		logChainFailure("responses: stream: all providers failed", res.FinalError, "model", req.Model)
		h.fail(c, req.Model, start, routes, res, 0)
		return
	}

	route := res.Route
	if res.CancelStream != nil {
		defer res.CancelStream()
	}
	c.Set("provider", route.Provider.Name())
	writeStreamHeader(c)
	alive.noteFallbackStream(route.ProviderModel, res.FallbackCount)

	// Agent Shield stream gate: strict mode buffers every event until the
	// final verdict; window mode checks a sliding buffer while emitting.
	var gate *responsesStreamGate
	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() {
		var keyID, teamID int64
		if key := middleware.GetAPIKeyFromContext(c); key != nil {
			keyID = key.ID
			if key.TeamID != nil {
				teamID = *key.TeamID
			}
		}
		gate = newResponsesStreamGate(h.guardrailSvc, req.Model, keyID, teamID, c.GetInt64("org_id"), c.Request.Context())
	}

	// Emit created first (held back in strict mode).
	startEvents := toGateEvents(builder.Start())
	if gate != nil && gate.strict {
		for _, ev := range startEvents {
			if !gate.Add(ev.typ, ev.payload) {
				break // cap overflow — Finish fails closed
			}
		}
	} else {
		writeGateEvents(c, startEvents)
	}

	// lastUsage accumulates every usage frame of the stream. The usage frame is
	// the chat upstream's LAST message, but it may report only part of the
	// counts (or be followed by usage-less frames), so frames are merged
	// field-wise instead of keeping only the final chunk.
	var lastUsage *domain.OpenAIChunkUsage
	var finishReason string
	var invokedTools []string // toolset: names accumulated from streamed tool_calls
	gotDone := false
	for chunk := range res.StreamCh {
		if chunk.Done {
			gotDone = true
			break
		}
		if chunk.Chunk == nil {
			continue
		}
		lastUsage = domain.MergeChunkUsage(lastUsage, chunk.Chunk.Usage)
		if len(chunk.Chunk.Choices) > 0 {
			responsesContentOf(c).noteText(chunk.Chunk.Choices[0].Delta.Content)
			responsesContentOf(c).noteText(chunk.Chunk.Choices[0].Delta.Refusal)
			responsesNoteStreamOutput(c, chunk.Chunk.Choices[0].Delta)
			if translator.StreamDeltaWrote(chunk.Chunk.Choices[0].Delta) {
				noteResponsesFirstToken(c)
			}
			invokedTools = append(invokedTools, streamToolCallNames(chunk.Chunk.Choices[0].Delta)...)
		}
		if len(chunk.Chunk.Choices) > 0 && chunk.Chunk.Choices[0].FinishReason != nil {
			finishReason = *chunk.Chunk.Choices[0].FinishReason
		}
		evs := toGateEvents(builder.Next(chunk.Chunk))
		if gate == nil {
			writeGateEvents(c, evs)
			continue
		}
		if gate.strict {
			ok := true
			for _, ev := range evs {
				// Add first (so leaf fragments reference a valid event index),
				// then record at once: an event's leaves attach to the last
				// event added. Recording only after the whole chunk was added
				// attached every leaf to the chunk's last event — a chunk that
				// carries text and a tool call got its text mask written into
				// the tool call, and its text went out as it was.
				if !gate.Add(ev.typ, ev.payload) || !gate.RecordLeaves(extractGateLeaves(ev.typ, ev.payload)) {
					ok = false
					break
				}
			}
			if !ok {
				break // cap overflow — Finish fails closed
			}
			continue
		}
		// Window mode: record, emit, check.
		gateRecordEvents(gate, evs)
		writeGateEvents(c, evs)
		if blocked := gate.WindowCheck(c.Request.Context()); blocked != nil {
			writeResponsesGuardrailError(c, blocked)
			usage := lastUsage.ToUsage()
			c.Set("input_tokens", usage.PromptTokens)
			c.Set("output_tokens", usage.CompletionTokens)
			setUsageCacheCtx(c, usage)
			h.observeResponsesStreamTools(c, route, req, invokedTools)
			h.logSuccess(c, route, req, start, res.FallbackCount, 0)
			return
		}
		gate.WindowSlide()
	}
	// 断点 D 修复(流式):usage 重建保留 cache/reasoning/dialect 全部字段。
	usage := lastUsage.ToUsage()
	// G6: token data was already in hand (lastChunk.Usage) but never recorded.
	// Feed context (P1 RoutingStats) + usage_logs (P2) + price (G3).
	c.Set("input_tokens", usage.PromptTokens)
	c.Set("output_tokens", usage.CompletionTokens)
	setUsageCacheCtx(c, usage)
	c.Set("input_price", route.InputPrice)
	c.Set("output_price", route.OutputPrice)
	// The stream's terminal marker is the upstream's to send. Without it
	// nothing completed — the stream was cut, went silent until the idle
	// watchdog, or carried an error frame — and a response.completed built
	// from whatever had arrived presented that as the whole answer (half a
	// tool call's arguments included). The client is told the stream broke
	// off, as the chat and messages streams tell theirs. A client that
	// already left is not written to.
	interrupted := !gotDone && c.Request.Context().Err() == nil
	var endEvents []gateEvent
	if interrupted {
		slog.Warn("responses 3B stream ended without a terminal event",
			"provider", route.Provider.Name(), "finish_reason", finishReason)
	} else {
		// The terminal events repeat the whole reply (output_text.done,
		// output_item.done, response.completed). In strict mode they go
		// through the gate with everything else: written around it, they
		// carried the unmasked text after every delta had been masked.
		endEvents = toGateEvents(builder.Finish(usage, finishReason, req.Model))
	}
	if gate != nil && gate.strict {
		for _, ev := range endEvents {
			if !gate.Add(ev.typ, ev.payload) || !gate.RecordLeaves(extractGateLeaves(ev.typ, ev.payload)) {
				break // cap overflow — Finish fails closed
			}
		}
		fin := gate.Finish(c.Request.Context())
		if fin.decision == guardrail.StrictBlock {
			writeResponsesGuardrailError(c, fin.result)
			h.observeResponsesStreamTools(c, route, req, invokedTools)
			h.logSuccess(c, route, req, start, res.FallbackCount, 0)
			return
		}
		writeGateEvents(c, fin.events)
		if fin.decision == guardrail.StrictMasked && fin.result != nil {
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", fin.result.RuleName)
		}
	} else if gate != nil {
		if blocked := gate.WindowFinal(c.Request.Context()); blocked != nil {
			writeResponsesGuardrailError(c, blocked)
			h.observeResponsesStreamTools(c, route, req, invokedTools)
			h.logSuccess(c, route, req, start, res.FallbackCount, 0)
			return
		}
		writeGateEvents(c, endEvents)
	} else {
		writeGateEvents(c, endEvents)
	}
	if interrupted {
		writeResponsesStreamInterrupted(c, "upstream stream ended before a terminal event")
	} else {
		_, _ = c.Writer.Write([]byte("data: [DONE]\n\n")) // best-effort client write
		c.Writer.Flush()
	}
	h.observeResponsesStreamTools(c, route, req, invokedTools)
	// A stream that is neither complete nor cut was abandoned by the client. (A
	// stream the handler's own guard ended does not get here: its verdict was
	// recorded.) A stream the route's output gate stopped (incremental
	// inspection) does get here — its writes fail and its request is cancelled,
	// which reads as a client that left.
	noteStreamEnd(c, streamEndOf(gotDone, middleware.StreamStoppedByGate(c), !gotDone && !interrupted))
	h.logSuccess(c, route, req, start, res.FallbackCount, 0)
}

// --- helpers ---

// responsesError is the Responses-API error envelope.
func responsesError(c *gin.Context, status int, code, message, param string) {
	c.JSON(status, gin.H{
		"type":    "error",
		"code":    code,
		"message": message,
		"param":   param,
	})
}

// refuseRequest answers a request the gateway will not dispatch because of
// what it asks for — a field the upstream would read otherwise, a reference
// to the operator's account, a feature the model cannot serve — and files it
// under the model, with the rule that refused it. Left to the usage
// middleware, the row would name no model and say only "bad_request": after
// an upgrade that adds a rule, a wave of these would show per endpoint and
// nowhere per model.
func (h *ResponsesHandler) refuseRequest(c *gin.Context, model string, status int, stage, message, param string) {
	logRequestStageError(h.usageSvc, c, "responses", model, status, "invalid_request_error", stage, message)
	responsesError(c, status, "invalid_request_error", message, param)
}

func writeStreamHeader(c *gin.Context) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Status(http.StatusOK)
}

// peekResponseID extracts the top-level "id" from a JSON response body (best-effort).
func peekResponseID(raw []byte) string {
	var v struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &v) == nil {
		return v.ID
	}
	return ""
}

// streamRawWithPeek copies upstream SSE bytes to the client. For the first
// response.created event it extracts the response id and binds the session.
// For the TERMINAL Responses event it extracts the real usage
// (方案〇号, docs/design/responses-billing-observability.md): without this,
// 3A streaming rows logged ESTIMATED input and ZERO output tokens — the
// estimate fallback in the handler's defer only fires when nothing better
// was captured. Read-only: every line is forwarded as the upstream wrote it,
// whatever the peek parses — but for the model name of an event that carries
// the response, which is the client's (relayResponsesDataLine). Lines are
// capped (responsesSSEReader), and a client that stops reading ends the relay
// instead of being written to until the upstream runs dry.
func streamRawWithPeek(c *gin.Context, rc io.Reader, session *router.SessionAffinity, providerName string) error {
	src := newResponsesSSEReader(rc)
	peek := &responsesStreamPeek{}
	for {
		line, err := src.readLine()
		if err != nil && responsesTailLapsed(c) {
			// The tail window passed after the terminal event and the gateway
			// closed the body. What was in flight is not a line the upstream
			// finished writing, and is not sent on; the stream is closed out
			// as the complete one it is.
			return responsesRelayEndOfStream(c, peek, providerName)
		}
		if err != nil {
			if errors.Is(err, errResponsesLineTooLong) {
				slog.Warn("responses 3A stream: upstream line exceeds the cap, ending the relay",
					"provider", providerName, "cap_bytes", responsesMaxSSELineBytes)
				writeResponsesStreamInterrupted(c, "upstream stream line exceeds the size limit")
				return &responsesRelayError{cause: err, told: true}
			}
			if len(line) > 0 && err == io.EOF {
				// the last line, which the upstream ended without a newline
				_ = relayResponsesDataLine(c, line, session, providerName, peek)
				return responsesRelayEndOfStream(c, peek, providerName)
			}
			if err == io.EOF {
				return responsesRelayEndOfStream(c, peek, providerName)
			}
			// A line cut by the failure is not a line the upstream wrote: sent
			// on as it was, half a JSON event reached the client as a whole
			// one, and the stream was closed out as if it had ended cleanly.
			return responsesRelayStopped(err)
		}
		if werr := relayResponsesDataLine(c, line, session, providerName, peek); werr != nil {
			return werr
		}
	}
}

// responsesSSEPayload returns the JSON payload of a "data:" SSE line (the
// space after the colon is optional on the SSE wire).
func responsesSSEPayload(line string) ([]byte, bool) {
	return responsesSSEPayloadBytes([]byte(line))
}

func responsesSSEPayloadBytes(line []byte) ([]byte, bool) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return nil, false
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(payload) == 0 || string(payload) == "[DONE]" {
		return nil, false
	}
	return payload, true
}

// responsesTerminalEvents are the Responses stream events that end a stream.
// Every one of them carries the authoritative response object: response.completed
// (normal), response.incomplete (max_output_tokens / content filter reached) and
// response.failed. Usage must be read from whichever arrives — reading only
// response.completed billed an incomplete stream as zero tokens.
var responsesTerminalEvents = map[string]bool{
	"response.completed":  true,
	"response.incomplete": true,
	"response.failed":     true,
}

// responsesRawTerminalKey marks a 3A stream that passed a terminal event. The
// stream that ends without one did not finish, whoever ended it.
const responsesRawTerminalKey = "responses_raw_terminal"

// responsesTailKey holds the relay's *provider.StreamTail. It is armed when
// the stream's terminal event goes by, and bounds the wait for an upstream
// that then holds the connection open without [DONE] — the relay used to sit
// on a complete answer until the idle watchdog cut the stream, and told the
// client it was interrupted. Absent when a relay runs without a body to
// close (unit tests), and then nothing is bounded.
const responsesTailKey = "responses_tail"

// responsesTailLapsed reports whether the tail window passed and the gateway
// closed the upstream body itself.
func responsesTailLapsed(c *gin.Context) bool {
	if v, ok := c.Get(responsesTailKey); ok {
		return v.(*provider.StreamTail).Lapsed()
	}
	return false
}

// responsesStreamPeek tracks what a 3A stream relay has already extracted.
type responsesStreamPeek struct {
	bound    bool
	usageSet bool
	terminal bool
}

// errResponsesNoTerminal is a stream the upstream ended without a terminal
// event — not a verdict on the response, just an end.
var errResponsesNoTerminal = errors.New("upstream stream ended before a terminal event")

// responsesRelayEndOfStream closes out a relay that reached the upstream's
// EOF. A stream that passed no terminal event was cut — the body simply
// ended, or went silent until the idle watchdog — and used to end for the
// client exactly as a complete one does: no response.completed, no error,
// nothing to tell a truncated answer from the whole of it. The client is
// told the stream broke off; a client that already left is not written to.
func responsesRelayEndOfStream(c *gin.Context, peek *responsesStreamPeek, providerName string) error {
	if peek.terminal {
		return nil
	}
	slog.Warn("responses 3A stream: upstream ended the stream without a terminal event",
		"provider", providerName)
	if c.Request.Context().Err() == nil {
		writeResponsesStreamInterrupted(c, "upstream stream ended before a terminal event")
	}
	return &responsesRelayError{cause: errResponsesNoTerminal, told: true}
}

// noteResponsesDataEvent reads one Responses SSE data payload for the facts the
// relay must extract while copying bytes through unread — the response id to
// bind the session (response.created), the authoritative usage and the executed
// builtin tools of the terminal event, the model the response names — and
// returns the payload as the client is to receive it: the upstream's, with the
// model replaced by the client's own where the event names another (see
// responsesEventForClient). It is the single extraction point shared by the
// plain relay and the guardrail relay, so a stream is settled on the same
// numbers and tells the same model whichever path served it.
func noteResponsesDataEvent(c *gin.Context, payload []byte, session *router.SessionAffinity, providerName string, peek *responsesStreamPeek) []byte {
	var ev struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
		Item  struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"item"`
		Response struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
				// 断点 C:terminal 事件的 cache/reasoning 观测字段。
				InputTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"input_tokens_details"`
				OutputTokensDetails *struct {
					ReasoningTokens int `json:"reasoning_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(payload, &ev) != nil {
		return payload
	}
	if responsesTerminalEvents[ev.Type] || ev.Type == "error" {
		peek.terminal = true
		c.Set(responsesRawTerminalKey, true)
		// The stream's last word: only the sentinel may follow it.
		if v, ok := c.Get(responsesTailKey); ok {
			v.(*provider.StreamTail).Arm()
		}
	}
	// Content log (3A stream): the reply text is the output_text deltas — the
	// same "what the upstream produced" rule the chat/messages streams record.
	if ev.Type == "response.output_text.delta" {
		responsesContentOf(c).noteText(ev.Delta)
	}
	// The output tally follows the same rule as the guardrail: what the model
	// wrote is output — text, reasoning, refusals, what went into a tool call.
	if responsesTextDelta[ev.Type] || responsesArgumentsDelta[ev.Type] {
		responsesOutputTallyOf(c).Add(ev.Delta)
	}
	// The clock of the time to first token starts with the first thing the
	// model wrote; checked only until then.
	if _, arrived := c.Get(responsesFirstTokenKey); !arrived && translator.ResponsesEventWrote(ev.Type, payload) {
		noteResponsesFirstToken(c)
	}
	if !peek.bound && ev.Type == "response.created" && ev.Response.ID != "" {
		// Recorded as this key's: only it may continue the response.
		if session.Enabled() {
			session.BindResponse(context.Background(), ev.Response.ID, providerName, apiKeyIDOf(c))
		}
		peek.bound = true
	}
	// A reasoning item's id is recorded as this key's too: a later turn may
	// send the item back by id alone, and the upstream would then fetch what
	// it stored for whoever the item was issued to.
	if ev.Item.Type == "reasoning" && ev.Item.ID != "" && session.Enabled() {
		session.BindResponse(context.Background(), ev.Item.ID, providerName, apiKeyIDOf(c))
	}
	if peek.usageSet || !responsesTerminalEvents[ev.Type] {
		return responsesEventForClient(c, payload, ev.Response.Model)
	}
	// The terminal event carries the authoritative usage; a failed terminal may
	// omit it (usageSet stays false and the handler's estimate fallback governs).
	if ev.Response.Usage != nil {
		c.Set("input_tokens", ev.Response.Usage.InputTokens)
		c.Set("output_tokens", ev.Response.Usage.OutputTokens)
		// 断点 C 修复(3A 流式):terminal 事件的
		// input_tokens_details.cached_tokens 与 reasoning 一并取出。
		if ev.Response.Usage.InputTokensDetails != nil {
			c.Set("cache_read_tokens", ev.Response.Usage.InputTokensDetails.CachedTokens)
		}
		if ev.Response.Usage.OutputTokensDetails != nil {
			c.Set("reasoning_tokens", ev.Response.Usage.OutputTokensDetails.ReasoningTokens)
		}
		peek.usageSet = true
	}
	// 方案 L1 stream: executed tool types from the terminal object's output
	// items (read-only, types only).
	setResponsesBillingOutput(c, payload)
	return responsesEventForClient(c, payload, ev.Response.Model)
}

func setResponsesUsage(c *gin.Context, raw []byte) {
	var v struct {
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			// 断点 C 修复:3A raw 透传此前只解码两字段,上游真实上报的
			// input_tokens_details.cached_tokens 被丢弃。
			InputTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails *struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &v) == nil {
		c.Set("input_tokens", v.Usage.InputTokens)
		c.Set("output_tokens", v.Usage.OutputTokens)
		if v.Usage.InputTokensDetails != nil {
			c.Set("cache_read_tokens", v.Usage.InputTokensDetails.CachedTokens)
		}
		if v.Usage.OutputTokensDetails != nil {
			c.Set("reasoning_tokens", v.Usage.OutputTokensDetails.ReasoningTokens)
		}
	}
}

// engineCacheCreatedKey is where the translated paths stash what the engine's
// KV prefix cache wrote (vLLM created_cache_tokens), for logSuccess to record.
const engineCacheCreatedKey = "engine_cache_created_tokens"

func setResponsesUsageFromResponse(c *gin.Context, r *domain.ResponsesResponse) {
	c.Set("input_tokens", r.Usage.InputTokens)
	c.Set("output_tokens", r.Usage.OutputTokens)
	// 断点 D 修复:翻译器已把 cached_tokens 填进
	// r.Usage.InputTokensDetails,此前在 gin context 边界丢弃。
	if r.Usage.InputTokensDetails != nil {
		c.Set("cache_read_tokens", r.Usage.InputTokensDetails.CachedTokens)
	}
	c.Set("cache_creation_tokens", r.Usage.CacheCreationTokens)
	if r.Usage.CacheCreation1hTokens > 0 {
		c.Set("cache_creation_1h_tokens", r.Usage.CacheCreation1hTokens)
	}
	if r.Usage.OutputTokensDetails != nil {
		c.Set("reasoning_tokens", r.Usage.OutputTokensDetails.ReasoningTokens)
	}
	c.Set(engineCacheCreatedKey, r.Usage.EngineCacheCreatedTokens)
}

// setUsageCacheCtx stashes the cache/reasoning observability fields from a
// rebuilt upstream usage (3B stream path) — read by logSuccess (G-R4 fix).
func setUsageCacheCtx(c *gin.Context, u domain.OpenAIUsage) {
	// Standard cached_tokens and the DeepSeek dialect field both count.
	c.Set("cache_read_tokens", u.CacheReadTokens())
	c.Set("cache_creation_tokens", u.CacheCreationTokens)
	if c1h := u.CacheCreation1hTokens(); c1h > 0 {
		c.Set("cache_creation_1h_tokens", c1h)
	}
	if u.CompletionTokensDetails != nil {
		c.Set("reasoning_tokens", u.CompletionTokensDetails.ReasoningTokens)
	}
	c.Set(engineCacheCreatedKey, u.CreatedCacheTokens())
}

// errResponsesNoStreamRoute is what the client is told when no route could
// take a streaming request.
var errResponsesNoStreamRoute = errors.New("no streaming route could take the request")

// fail answers a dispatch no route could serve, and files it. The client
// gets what the chat handlers give theirs: the upstream's own status where
// its rejection is the client's to see (400, 422, 429), 502 otherwise; a
// message without infrastructure detail; the upstream's Retry-After. It used
// to be a blanket 502 that repeated the raw error — for a transport failure,
// the upstream's URL and address included. The row carries the status the
// client got and the upstream's code / type / param.
func (h *ResponsesHandler) fail(c *gin.Context, model string, start time.Time, routes []*router.RouteResult, result *service.FallbackResult, retryCount int) {
	err := result.FinalError
	if err == nil {
		err = errResponsesNoStreamRoute
	}
	route := service.LastAttemptRoute(result, routes)
	if route != nil {
		// G7: attribute the failure to the last-attempted provider so P1
		// RoutingStats (which skips when provider=="") records failed requests.
		c.Set("provider", route.Provider.Name())
	}
	if c.Writer.Written() {
		// A 200 stream is already out — a keep-alive committed it while the
		// chain waited for a first frame that never came: the status can no
		// longer say it.
		writeResponsesStreamFailure(c, err)
	} else {
		responsesFail(c, err)
	}
	h.logRejection(c, route, model, mapProviderErrorStatus(err), failureErrorType(err), errorInfo(err), start, result.FallbackCount, retryCount)
}

// responsesFail writes the client's half of a failed dispatch (see fail).
func responsesFail(c *gin.Context, err error) {
	providerRetryAfterHeader(c, err)
	responsesError(c, mapProviderErrorStatus(err), responsesFailureCode(err), safeProviderError(err), errorInfo(err).Param)
}

// responsesFailureCode is the code of a failed dispatch: rate_limit_exceeded
// for a 429, invalid_request_error for the upstream's own verdict on the
// request (whichever status it used), server_error for everything else.
func responsesFailureCode(err error) string {
	switch {
	case mapProviderErrorStatus(err) == http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	case mapProviderErrorStatus(err) == http.StatusBadRequest || mapProviderErrorStatus(err) == http.StatusUnprocessableEntity || provider.RequestRejection(err):
		return "invalid_request_error"
	}
	return "server_error"
}

// writeResponsesStreamFailure is responsesFail for a stream that is already
// out as a 200 — a keep-alive committed it while the chain waited for a first
// frame that never came, so the status can no longer say it. The same error,
// as the error event and the terminal [DONE] every other cut stream ends with.
func writeResponsesStreamFailure(c *gin.Context, err error) {
	payload, _ := json.Marshal(map[string]any{
		"type":    "error",
		"code":    responsesFailureCode(err),
		"message": safeProviderError(err),
		"param":   errorInfo(err).Param,
	})
	_ = relayResponsesEvent(c, "error", payload)
	_ = relayResponsesLine(c, []byte("data: [DONE]\n\n"))
}

// logRejection files a /v1/responses request an upstream refused. route is
// the route that answered last (nil when none did). The row carries the
// status the client got and the upstream's own code / type / param, as the
// chat handlers record them for the same outcome.
func (h *ResponsesHandler) logRejection(c *gin.Context, route *router.RouteResult, model string, statusCode int, errType string, det errorDetail, start time.Time, fallbackCount, retryCount int) {
	c.Set("usage_logged", true)
	if h.usageSvc == nil {
		return
	}
	var keyID, teamID, providerID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		keyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	if route != nil {
		providerID = route.ProviderRow.ID
	}
	var attempts datatypes.JSON
	if v, ok := c.Get("responses_attempts"); ok {
		attempts, _ = v.(datatypes.JSON)
	}
	// U-32: the row goes through the same WAL-backed billing channel as every
	// other usage event, never through a bare goroutine writing the DB.
	submitAttributedUsage(h.usageSvc, c, &service.UsageEntry{
		GinRequestID:       c.GetString("request_id"),
		RouteType:          "responses",
		ModelRequested:     model,
		ProviderID:         providerID,
		APIKeyID:           keyID,
		TeamID:             teamID,
		OrgID:              c.GetInt64("org_id"),
		StatusCode:         statusCode,
		ErrorType:          errType,
		ErrorMessage:       det.Message,
		UpstreamStatus:     det.UpstreamStatus,
		UpstreamErrorCode:  det.Code,
		UpstreamErrorType:  det.Type,
		UpstreamErrorParam: det.Param,
		ErrorStage:         det.Stage,
		Attempts:           attempts,
		PriceMultiplier:    readPriceMultiplier(c),
		LatencyMs:          time.Since(start).Milliseconds(),
		FallbackCount:      fallbackCount,
		RetryCount:         retryCount,
		SessionID:          c.GetHeader("X-Session-ID"),
	}, nil)
}

// responsesGuardrailCtx snapshots the guardrail context flags for usage
// logging (must be read before any async goroutine touches the pooled
// gin.Context).
func responsesGuardrailCtx(c *gin.Context) (triggered bool, rule string, truncated bool) {
	if v, ok := c.Get("guardrail_triggered"); ok {
		if b, _ := v.(bool); b {
			triggered = true
		}
	}
	if v, ok := c.Get("guardrail_rule"); ok {
		if s, _ := v.(string); s != "" {
			rule = s
		}
	}
	if v, ok := c.Get("guardrail_truncated"); ok {
		if b, _ := v.(bool); b {
			truncated = true
		}
	}
	return
}

// responsesContent is what the content log records for one /v1/responses
// request — the same two fields the chat/messages handlers store under that
// switch: the LAST user input and the model's reply text. HandleResponses
// creates it only when the content log is on and parks it on the gin.Context;
// every writer and the final read run on the handler goroutine, before the
// async usage submit (U-32). Every method is nil-safe: with the log off the
// holder is nil and a call parses nothing.
type responsesContent struct {
	userInput string
	reply     strings.Builder
}

const responsesContentKey = "responses_content"

func responsesContentOf(c *gin.Context) *responsesContent {
	v, ok := c.Get(responsesContentKey)
	if !ok {
		return nil
	}
	cc, _ := v.(*responsesContent)
	return cc
}

// noteText appends one streamed reply delta: the response.output_text.delta
// payloads of a 3A raw stream, or the chat delta.Content a 3B translation
// turns into them.
func (cc *responsesContent) noteText(s string) {
	if cc == nil || s == "" || cc.reply.Len() >= maxResponseBuffer {
		return
	}
	cc.reply.WriteString(s)
}

// noteReply records the reply of a NON-STREAM Responses body: the text of its
// message output items. Called after the output guardrail, so it is what the
// client was sent.
func (cc *responsesContent) noteReply(body []byte) {
	if cc == nil {
		return
	}
	cc.noteText(responsesReplyText(body))
}

// forUsage returns the two content-log fields of the usage row, truncated to
// the content-log cap; both empty when the content log is off.
func (cc *responsesContent) forUsage() (userMessage, modelResponse string) {
	if cc == nil {
		return "", ""
	}
	return truncateContent(cc.userInput), truncateContent(cc.reply.String())
}

// responsesLastUserInput extracts the last user message of a Responses
// request's polymorphic `input`: a bare string, or an array of items whose
// message content is itself a string or an array of typed parts. Mirrors
// extractLastOpenAIUserMessage on the chat surface.
func responsesLastUserInput(req *domain.ResponsesRequest) string {
	raw := req.Input
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var items []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	last := ""
	for _, item := range items {
		if item.Role == "user" {
			last = responsesPartText(item.Content)
		}
	}
	return last
}

// responsesPartText joins the text of one message's content: a string, or an
// array of typed parts of which only the text-bearing ones count.
func responsesPartText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var out []string
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			if p.Text != "" {
				out = append(out, p.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}

// responsesReplyText extracts the text of the message items in a Responses
// body's output array — the assistant's reply as chat completions spells it
// (message content). Reasoning summaries and tool-call arguments are left out
// so a streamed and a non-streamed reply of the same turn record the same
// thing.
func responsesReplyText(body []byte) string {
	var v struct {
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	var out []string
	for _, item := range v.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			if part.Text != "" {
				out = append(out, part.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}

// logSuccess records a successful /v1/responses dispatch to usage_logs and feeds
// latency. Tokens are read from gin.Context (set by setResponsesUsage*); price
// from the chosen route. Mirrors the OpenAI handler's success-path logging so
// P1 RoutingStats and P2 /admin/routing/stats cover /v1/responses.
func (h *ResponsesHandler) logSuccess(c *gin.Context, route *router.RouteResult, req *domain.ResponsesRequest, start time.Time, fallbackCount, retryCount int) {
	h.logDispatch(c, route, req, start, fallbackCount, retryCount, nil)
}

// logRefused records a /v1/responses dispatch whose answer the guardrail
// refused: the tokens and the cost of a delivered one (the upstream generated
// and billed them), the refusal's status, and the guardrail as the reason. The
// row the usage middleware writes on its own carried neither tokens nor model.
func (h *ResponsesHandler) logRefused(c *gin.Context, route *router.RouteResult, req *domain.ResponsesRequest, start time.Time, fallbackCount, retryCount int, rej guardrailRejection) {
	h.logDispatch(c, route, req, start, fallbackCount, retryCount, &rej)
}

func (h *ResponsesHandler) logDispatch(c *gin.Context, route *router.RouteResult, req *domain.ResponsesRequest, start time.Time, fallbackCount, retryCount int, refused *guardrailRejection) {
	if route == nil {
		return
	}
	model := req.Model
	orgID := c.GetInt64("org_id")
	var keyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		keyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	inTok, _ := c.Get("input_tokens")
	outTok, _ := c.Get("output_tokens")
	inputTokens, _ := inTok.(int)
	outputTokens, _ := outTok.(int)
	// Whether the input count is the upstream's own or an estimate decides if the
	// calibration may learn from this turn.
	inputFromUpstream := inputTokens > 0
	// Both counts were missing and the gateway estimated the turn (see
	// model.UsageLog.TokensEstimated).
	tokensEstimated := inputTokens == 0 && outputTokens == 0
	if inputTokens == 0 && outputTokens == 0 {
		// A 2xx answer the upstream reported no usage for. A row that reads
		// like a measured zero bills the turn at nothing — the upstream did
		// run it. Estimate it instead, as the chat handlers do for a stream
		// that carried no usage frame.
		inputTokens, outputTokens = responsesEstimateOf(c)
		c.Set("input_tokens", inputTokens)
		c.Set("output_tokens", outputTokens)
		inputFromUpstream = false
	}
	// Read guardrail flags before the async submit: gin contexts are pooled
	// and must not be touched after the handler returns.
	grTriggered, grRule, grTruncated := responsesGuardrailCtx(c)
	// G-R2: attempts timeline (incl. param strips) stashed by the dispatch
	// closures before logSuccess runs.
	var attempts datatypes.JSON
	if v, ok := c.Get("responses_attempts"); ok {
		attempts, _ = v.(datatypes.JSON)
	}
	// G-R4 fix: upstream prompt-cache + reasoning observability — stashed by
	// the setters/peeks above, previously parsed-but-discarded.
	cacheRead, _ := c.Get("cache_read_tokens")
	cacheReadTokens, _ := cacheRead.(int)
	cacheCreation, _ := c.Get("cache_creation_tokens")
	cacheCreationTokens, _ := cacheCreation.(int)
	cacheCreation1h, _ := c.Get("cache_creation_1h_tokens")
	cacheCreation1hTokens, _ := cacheCreation1h.(int)
	reasoning, _ := c.Get("reasoning_tokens")
	reasoningTokens, _ := reasoning.(int)
	// Engine KV prefix cache writes: set on the translated paths only (a raw
	// passthrough's usage is read off the Responses JSON, which has no known
	// field for it); recorded, never priced.
	engineCacheCreated, _ := c.Get(engineCacheCreatedKey)
	engineCacheCreatedTokens, _ := engineCacheCreated.(int)
	latency := time.Since(start).Milliseconds()
	pn := route.Provider.Name()
	c.Set("usage_logged", true)
	// 方案 L1/L2 audit + settlement: assemble the billing payload (tier /
	// requested / executed), price it with the mapping's configured
	// multipliers and tool prices (neutral when unconfigured), and persist
	// alongside the usage row. The mapping's prompt-cache pricing (same
	// extra_config keys as /v1/chat/completions; no adjustment unless set)
	// applies to the token cost, and its signed discount rides the usage row.
	billing := billingFromContext(c)
	// The context tier of a pricing rule was chosen on the estimated prompt
	// size when the route was resolved; re-run it with the tokens the
	// upstream reported, so the ledger and the routing stats quote one price.
	route.Reprice(inputTokens)
	c.Set("input_price", route.InputPrice)
	c.Set("output_price", route.OutputPrice)
	cost, cacheDiscount := computeResponsesSettlementPricedWithTTL(billing, parseResponsesBillingConfig(route.ExtraConfig),
		inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens, cacheCreation1hTokens, route.InputPrice, route.OutputPrice,
		service.CachePricingOf(service.DefaultCachePricing("responses"), route.ExtraConfig))
	billing.Cost = cost
	// Hand the priced cost to ReportBudgetUsage, which runs after this handler
	// returns. Without it the middleware falls back to tokens x list price, and
	// every mapping with a tier multiplier, tool prices or a cache multiplier
	// charged the budget LESS than the ledger row it just wrote.
	c.Set("cost", cost.TotalCost)
	toolsJSON, _ := json.Marshal(billing)
	// U-32: extract EVERYTHING from the pooled gin.Context BEFORE the async
	// submit — the old closure called readPriceMultiplier(c) and
	// c.GetHeader("X-Session-ID") after the handler returned, reading a
	// context the pool may have already handed to ANOTHER request (billing
	// attribution cross-request pollution).
	priceMult := readPriceMultiplier(c)
	sessionID := c.GetHeader("X-Session-ID")
	userMessage, modelResponse := responsesContentOf(c).forUsage()
	entry := &service.UsageEntry{
		GinRequestID:             c.GetString("request_id"),
		RouteType:                "responses",
		ModelRequested:           model,
		ModelUsed:                route.ProviderModel,
		ProviderID:               route.ProviderRow.ID,
		APIKeyID:                 keyID,
		TeamID:                   teamID,
		OrgID:                    orgID,
		InputTokens:              inputTokens,
		OutputTokens:             outputTokens,
		InputPrice:               route.InputPrice,
		OutputPrice:              route.OutputPrice,
		PricingDetail:            datatypes.JSON(route.PricingDetail(inputTokens)),
		StatusCode:               http.StatusOK,
		LatencyMs:                latency,
		FirstTokenMs:             responsesFirstTokenMs(c, start),
		FallbackCount:            fallbackCount,
		RetryCount:               retryCount,
		Attempts:                 attempts,
		CacheReadTokens:          cacheReadTokens,
		CacheCreationTokens:      cacheCreationTokens,
		CacheCreation1hTokens:    cacheCreation1hTokens,
		ReasoningTokens:          reasoningTokens,
		EngineCacheCreatedTokens: engineCacheCreatedTokens,
		PriceMultiplier:          priceMult,
		ServiceTier:              billing.ServiceTier,
		ToolsUsed:                toolsJSON,
		PrecomputedCost:          cost.TotalCost,
		CacheDiscount:            &cacheDiscount,
		// What the billing lines need to split the cost: the cache pricing and
		// the service tier the token part was computed under, and the builtin
		// tool fees — the same inputs as the settlement two calls above.
		PricingInputs: service.TokenPricingInputs(service.CachePricingOf(service.DefaultCachePricing("responses"), route.ExtraConfig), cost.TierMult).
			WithTools(service.BuiltinToolFees(billing.Executed, parseResponsesBillingConfig(route.ExtraConfig).ToolPrices)),
		SessionID:          sessionID,
		TemplateID:         readTemplateID(c),
		GuardrailTriggered: grTriggered,
		GuardrailRule:      grRule,
		GuardrailTruncated: grTruncated,
		UserMessage:        userMessage,
		ModelResponse:      modelResponse,
		StreamEnd:          c.GetString(streamEndKey),
		TokensEstimated:    tokensEstimated,
	}
	if refused != nil {
		refused.markRefused(entry)
		submitAttributedUsage(h.usageSvc, c, entry, nil)
		return
	}
	h.responsesContextAnalysis(c, req, route, inputTokens, inputFromUpstream).apply(entry)
	submitAttributedUsage(h.usageSvc, c, entry, func() {
		if h.latencySvc != nil {
			h.latencySvc.RecordLatency(context.Background(), pn, latency)
		}
	})
}

// ---- Responses billing observability (方案 L1/L2, community e340ad4) ----

// responsesBilling is the audit + settlement payload for one /v1/responses
// dispatch: the effective service tier, requested vs EXECUTED tool types
// (types only — never payloads), and the cost components the settlement
// applied. rides the usage row's ServiceTier/ToolsUsed columns.
type responsesBilling struct {
	ServiceTier string             `json:"service_tier,omitempty"`
	Requested   []string           `json:"requested,omitempty"`
	Executed    []string           `json:"executed,omitempty"`
	Cost        *responsesCostInfo `json:"cost,omitempty"`
}

type responsesCostInfo struct {
	TokenCost float64 `json:"token_cost"`
	TierMult  float64 `json:"tier_mult"`
	ToolCost  float64 `json:"tool_cost"`
	TotalCost float64 `json:"total_cost"`
}

// responsesBillingConfig mirrors router's extraConfig billing keys (方案 L2):
// neutral defaults — missing multiplier = 1.0, missing tool price = free.
type responsesBillingConfig struct {
	ServiceTierMultipliers map[string]float64 `json:"service_tier_multipliers"`
	ToolPrices             map[string]float64 `json:"tool_prices"`
}

func parseResponsesBillingConfig(raw json.RawMessage) responsesBillingConfig {
	// One implementation for the gateway and the admin playground (service
	// package); the handler keeps its own config type.
	p := service.ParseResponsesPricing(raw)
	return responsesBillingConfig{ServiceTierMultipliers: p.ServiceTierMultipliers, ToolPrices: p.ToolPrices}
}

// extractResponsesTierAndRequested reads the effective service tier and the
// REQUESTED tool types from the raw request body (read-only; 3B drops the
// tier at its struct gate — record reality: tier stays empty there).
func extractResponsesTierAndRequested(rawBody []byte) (tier string, requested []string) {
	return service.ResponsesRequestBilling(rawBody)
}

// extractExecutedToolTypes reads the EXECUTED output item types from a
// completed Responses object (non-stream result body or the terminal
// response.completed payload). Builtin tool executions surface as typed
// output items (web_search_call, file_search_call, computer_call, ...);
// types only, never payloads.
func extractExecutedToolTypes(payload []byte) []string {
	return service.ResponsesExecutedTools(payload)
}

// computeResponsesSettlement applies the 方案 L2 formula:
//
//	cost = (input×inPrice + output×outPrice) × tierMult + Σ(executed × price)
//
// Neutral when unconfigured (mult=1, no tool prices): the total then equals
// the plain token cost, so PrecomputedCost carries it without behavior change.
func computeResponsesSettlement(billing *responsesBilling, cfg responsesBillingConfig, inTok, outTok int, inPrice, outPrice float64) *responsesCostInfo {
	cost, _ := computeResponsesSettlementPriced(billing, cfg, inTok, outTok, 0, 0, inPrice, outPrice, service.CachePricing{})
	return cost
}

// computeResponsesSettlementPriced is computeResponsesSettlement with the
// mapping's prompt-cache pricing applied to the token cost (neutral unless the
// mapping sets cache_read_multiplier / cache_write_multiplier). The service
// tier scales the cache-adjusted token cost, hence the discount too. The
// second return is the signed discount: list-price token cost − billed token
// cost, tier-scaled, tools excluded.
func computeResponsesSettlementPriced(billing *responsesBilling, cfg responsesBillingConfig, inTok, outTok, cacheRead, cacheCreation int, inPrice, outPrice float64, pricing service.CachePricing) (*responsesCostInfo, float64) {
	return computeResponsesSettlementPricedWithTTL(billing, cfg, inTok, outTok, cacheRead, cacheCreation, 0, inPrice, outPrice, pricing)
}

func computeResponsesSettlementPricedWithTTL(billing *responsesBilling, cfg responsesBillingConfig, inTok, outTok, cacheRead, cacheCreation, cacheWrite1h int, inPrice, outPrice float64, pricing service.CachePricing) (*responsesCostInfo, float64) {
	// The formula lives in the service package so the admin playground bills
	// a Responses request exactly like the gateway does.
	var shared *service.ResponsesBilling
	if billing != nil {
		shared = &service.ResponsesBilling{ServiceTier: billing.ServiceTier, Requested: billing.Requested, Executed: billing.Executed}
	}
	cost, discount := service.ResponsesSettlementWithTTL(shared, service.ResponsesPricing{
		ServiceTierMultipliers: cfg.ServiceTierMultipliers, ToolPrices: cfg.ToolPrices,
	}, inTok, outTok, cacheRead, cacheCreation, cacheWrite1h, inPrice, outPrice, pricing)
	return &responsesCostInfo{
		TokenCost: cost.TokenCost,
		TierMult:  cost.TierMult,
		ToolCost:  cost.ToolCost,
		TotalCost: cost.TotalCost,
	}, discount
}

// billingFromContext assembles the audit payload from what the dispatch path
// already stashed on the gin context (setResponsesBilling is called by the
// non-stream result path and the stream peek's completed capture).
func billingFromContext(c *gin.Context) *responsesBilling {
	if v, ok := c.Get("responses_billing"); ok {
		if b, valid := v.(*responsesBilling); valid {
			return b
		}
	}
	return &responsesBilling{}
}

// setResponsesBillingOutput merges the EXECUTED tool types observed on a
// completed response (idempotent: last write wins, dedup inside).
func setResponsesBillingOutput(c *gin.Context, payload []byte) {
	b := billingFromContext(c)
	b.Executed = extractExecutedToolTypes(payload)
	c.Set("responses_billing", b)
}

// setResponsesBillingRequest stashes the request-side audit facts (tier +
// requested tool types) on the gin context for logSuccess to persist. Meant
// for a 3A raw-passthrough dispatch: the request body is what the upstream got.
func setResponsesBillingRequest(c *gin.Context, rawBody []byte) {
	b := billingFromContext(c)
	b.ServiceTier, b.Requested = extractResponsesTierAndRequested(rawBody)
	c.Set("responses_billing", b)
}

// setResponsesBillingTranslated is the request-side half for a TRANSLATED
// (3B) dispatch: the declared tool types only. The translation drops
// service_tier at its struct gate — the chat-completions upstream never saw
// the tier, so recording it would bill (service_tier_multipliers) a tier the
// request did not get. The tier is cleared rather than left unset: the stream
// path records request facts before it knows whether 3A or 3B serves, and a
// passthrough attempt that failed after connecting may already have set it.
func setResponsesBillingTranslated(c *gin.Context, rawBody []byte) {
	b := billingFromContext(c)
	_, b.Requested = extractResponsesTierAndRequested(rawBody)
	b.ServiceTier = ""
	c.Set("responses_billing", b)
}

// setResponsesBillingTier records the service tier once the dispatch is known
// to be served by a 3A raw passthrough (the stream path only learns this when
// a passthrough route has accepted the connection).
func setResponsesBillingTier(c *gin.Context, rawBody []byte) {
	b := billingFromContext(c)
	b.ServiceTier, _ = extractResponsesTierAndRequested(rawBody)
	c.Set("responses_billing", b)
}
