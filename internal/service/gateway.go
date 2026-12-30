package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/translator"
	"github.com/crosslink/pkg/token"
	"github.com/redis/go-redis/v9"
)

type GatewayService struct {
	resolver      *router.Resolver
	health        *provider.HealthTracker
	latencySvc    *LatencyService
	activeTracker ProviderLoadTracker
	budget        *provider.RetryBudget
	classifier    *ErrorClassifier
	guardRDB      *redis.Client   // P3a per-(provider,model) guardrails; nil = disabled
	guardExceed   GuardExceedHook // told when a dispatch pushes a cap over; nil = count-only
}

func NewGatewayService(resolver *router.Resolver, _ *provider.Registry, latencySvc *LatencyService, activeTracker ProviderLoadTracker, budget *provider.RetryBudget) *GatewayService {
	svc := &GatewayService{
		resolver:      resolver,
		latencySvc:    latencySvc,
		activeTracker: activeTracker,
		budget:        budget,
	}
	if resolver != nil {
		svc.health = resolver.Health()
	}
	return svc
}

// SetClassifier injects the error classifier used by fallback engines created by this
// service (NB1 injection chain).
func (s *GatewayService) SetClassifier(c *ErrorClassifier) { s.classifier = c }

// SetGuardRDB injects the Redis client used for P3a per-(provider,model)
// guardrail counters (covers the Anthropic dispatch path). nil disables.
func (s *GatewayService) SetGuardRDB(rdb *redis.Client) { s.guardRDB = rdb }

// SetGuardExceed injects the hook told when a dispatch pushes a
// per-(provider, model) cap over. nil leaves the counters count-only.
func (s *GatewayService) SetGuardExceed(fn GuardExceedHook) { s.guardExceed = fn }

type ChatResult struct {
	Response     *domain.AnthropicResponse
	InputTokens  int
	OutputTokens int
	// UsageFromUpstr reports whether the upstream sent a real input token count
	// (false: InputTokens is the gateway's estimate, as on the stream path).
	UsageFromUpstr bool
	// UsageEstimated: at least one of the counts is the gateway's estimate,
	// not a number the upstream reported (see model.UsageLog.TokensEstimated).
	UsageEstimated bool
	LatencyMs      int64
	ProviderName   string
	ProviderID     int64
	ModelUsed      string
	InputPrice     float64
	OutputPrice    float64
	// PricingDetail is the ledger record behind InputPrice / OutputPrice
	// (router.RouteResult); nil = the mapping's list prices.
	PricingDetail   []byte
	FallbackCount   int
	RetryCount      int
	ReasoningTokens int
	CacheReadTokens int
	// CacheCreationTokens: Anthropic prompt-cache write tokens; included in
	// InputTokens. Priced by the handler under CachePricing.
	CacheCreationTokens int
	// CacheCreation1hTokens is the subset of CacheCreationTokens written with
	// the 1-hour TTL (it takes the 1h write premium); 0 without a TTL split.
	CacheCreation1hTokens int
	// EngineCacheCreatedTokens is what the self-hosted engine's KV prefix
	// cache wrote (vLLM created_cache_tokens). Recorded, never priced.
	EngineCacheCreatedTokens int
	// CachePricing is the executed mapping's prompt-cache pricing: the
	// Anthropic-inbound default with the mapping's extra_config overrides
	// applied, so the handler bills the route that actually served.
	CachePricing CachePricing
	// Attempts carries the fallback timeline (incl. M0 ParamStrips audit
	// records) on SUCCESS too — the default-value strip happens on clean
	// requests, so the usage row needs the timeline beyond the error path.
	Attempts []FallbackAttempt
	// Plan-pool attribution of the serving route (docs/design/
	// coding-token-plan-pool.md §8.5): the account that served the request (0
	// = the provider's own key), whether the request left an exhausted pool
	// for pay-as-you-go, and whether KV-cache affinity picked the account.
	ProviderAccountID          int64
	PlanOverflow               bool
	PlanOverflowFromProviderID int64
	AffinityHit                bool
}

func (s *GatewayService) Chat(ctx context.Context, req *domain.AnthropicRequest, sessionID string, orgID int64) (*ChatResult, error) {
	start := time.Now()

	routes, err := s.resolver.Resolve(ctx, req.Model, orgID)
	if err != nil {
		return nil, fmt.Errorf("resolve route: %w", err)
	}

	routes = ExpandFallbackRoutes(ctx, s.resolver, routes, orgID)

	// P3 modality gate (design §5.2): chat/messages serve modality ""|"text";
	// every route explicitly otherwise = stable 400 sentinel.
	if gated, gerr := gateRoutesForModality(routes, "text"); gerr != nil {
		return nil, &RouteError{Inner: gerr, Model: req.Model}
	} else {
		routes = gated
	}

	openaiReq, err := translator.AnthropicToOpenAI(req, "")
	if err != nil {
		return nil, fmt.Errorf("translate request: %w", err)
	}

	// output_config eligibility (checklist §6.1): routes that can carry the
	// field come first, BEFORE the engine — MaxRetries truncation happens
	// ahead of any closure, and the handler reserves against the same
	// filtered set. Skips prepend to the attempts timeline. A chain with no
	// such route is left as configured: the request still goes out, and the
	// upstream decides.
	routes, effortSkips := FilterEffortEligibleRoutes(routes, openaiReq.Extensions)

	config := ResolveFallbackConfig(routes)
	engine := NewFallbackEngine(s.health, config)
	engine.SetClassifier(s.classifier)

	var totalRetries int
	// M0 audit: one strip batch per engine attempt (callFn invocation), zipped
	// onto result.Attempts after the run — see attachStripsToAttempts.
	var stripBatches [][]upstream.ParamStrip
	result := engine.ExecuteNonStream(ctx, routes, func(ctx context.Context, route *router.RouteResult) (any, error) {
		reqCopy := *openaiReq
		reqCopy.Model = route.ProviderModel
		// M3 §1.3: the shallow struct copy shares the envelope pointer — clone
		// it so a candidate that mutates extensions (per-candidate application
		// lands later) can never leak into the sibling candidate.
		reqCopy.Extensions = reqCopy.Extensions.Clone()
		// M3.2 execution half: apply the route's request_overrides (admin
		// wins) and gate client-carried dialect params by allowed_extensions —
		// on the clone, per candidate.
		ApplyRouteRequestOverrides(&reqCopy, route)
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		if s.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := AcquireDispatchGuard(ctx, s.guardRDB, pn, route.ProviderModel, GuardrailConfig{
					Concurrency: conc, RPM: rpm, OnExceed: BindGuardExceed(s.guardExceed, orgID, pn, route.ProviderModel),
				})
				defer release()
			}
		}
		if s.activeTracker != nil {
			s.activeTracker.Incr(ctx, pn)
		}
		retryCfg := route.RetryConfig
		if len(routes) > 1 {
			retryCfg.NumRetries = 0
		}
		var openaiResp *domain.OpenAIResponse
		var attemptStrips []upstream.ParamStrip
		rr := provider.WithRetry(ctx, retryCfg, s.budget, func(attemptCtx context.Context) error {
			attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
			attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
			attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
			attemptCtx = upstream.WithStripSink(attemptCtx, &attemptStrips)
			var callErr error
			openaiResp, callErr = route.Provider.Chat(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
			return callErr
		})
		stripBatches = append(stripBatches, attemptStrips)
		totalRetries += rr.RetriesUsed
		if s.activeTracker != nil {
			s.activeTracker.Decr(ctx, pn)
		}
		if s.guardRDB != nil {
			RecordDispatchOutcome(context.Background(), s.guardRDB, pn, route.ProviderModel, rr.Err)
		}
		if rr.Err != nil {
			return nil, rr.Err
		}
		return openaiResp, nil
	})
	AttachStripsToAttempts(result.Attempts, stripBatches)
	result.Attempts = append(effortSkips, result.Attempts...)

	if result.FinalError != nil {
		route := LastAttemptRoute(result, routes)
		if route != nil {
			return nil, &RouteError{Route: route, Inner: result.FinalError, Model: req.Model, FallbackCount: result.FallbackCount, RetryCount: totalRetries, Attempts: result.Attempts, PlanOverflow: result.PlanOverflow, PlanOverflowFromProviderID: result.PlanOverflowFromProviderID}
		}
		return nil, fmt.Errorf("all providers failed for model %s: %w", req.Model, result.FinalError)
	}

	openaiResp, ok := result.Response.(*domain.OpenAIResponse)
	if !ok || openaiResp == nil {
		return nil, fmt.Errorf("unexpected response type for model %s", req.Model)
	}
	route := result.Route

	anthropicResp, err := translator.OpenAIToAnthropic(openaiResp, req.Model)
	if err != nil {
		return nil, fmt.Errorf("translate response: %w", err)
	}

	latency := time.Since(start).Milliseconds()
	providerName := route.Provider.Name()
	// The upstream's numbers; for whichever it left at zero, an estimate of the
	// request and of what came back (the stream path books the same way). A
	// response booked as 0/0 was free to the key, the team and every budget
	// although the upstream generated and billed it.
	inputTokens, usageFromUpstr := openaiResp.Usage.PromptTokens, openaiResp.Usage.PromptTokens > 0
	if inputTokens == 0 {
		inputTokens = estimateInputTokens(openaiReq)
	}
	outputTokens := openaiResp.Usage.CompletionTokens
	if outputTokens == 0 {
		outputTokens = domain.EstimateOutputTokens(openaiResp)
	}
	SettlePlanAccount(ctx, route, inputTokens+outputTokens)
	slog.Info("request completed",
		"model", req.Model,
		"provider", providerName,
		"provider_model", route.ProviderModel,
		"latency_ms", latency,
		"input_tokens", inputTokens,
		"output_tokens", outputTokens,
	)

	if s.latencySvc != nil {
		s.latencySvc.RecordLatency(ctx, providerName, latency)
	}
	// The context tier of a pricing rule was chosen on the estimated prompt
	// size when the route was resolved; re-run it with the tokens the
	// upstream reported, so the result quotes the price the upstream bills.
	route.Reprice(inputTokens)
	return &ChatResult{
		Response:                   anthropicResp,
		InputTokens:                inputTokens,
		OutputTokens:               outputTokens,
		UsageFromUpstr:             usageFromUpstr,
		UsageEstimated:             !usageFromUpstr || openaiResp.Usage.CompletionTokens == 0,
		LatencyMs:                  latency,
		ProviderName:               providerName,
		ProviderID:                 route.ProviderRow.ID,
		ModelUsed:                  route.ProviderModel,
		InputPrice:                 route.InputPrice,
		OutputPrice:                route.OutputPrice,
		PricingDetail:              route.PricingDetail(inputTokens),
		Attempts:                   result.Attempts,
		FallbackCount:              result.FallbackCount,
		RetryCount:                 totalRetries,
		ReasoningTokens:            extractReasoningTokens(openaiResp.Usage.CompletionTokensDetails),
		CacheReadTokens:            domain.CacheReadTokensOf(openaiResp.Usage.PromptTokensDetails, openaiResp.Usage.PromptCacheHitTokens),
		CacheCreationTokens:        openaiResp.Usage.CacheCreationTokens,
		CacheCreation1hTokens:      cacheCreation1hTokens(openaiResp.Usage.AnthropicCacheCreation),
		EngineCacheCreatedTokens:   openaiResp.Usage.CreatedCacheTokens(),
		CachePricing:               CachePricingOf(DefaultCachePricing("anthropic"), route.ExtraConfig),
		ProviderAccountID:          route.AccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                route.AffinityHit,
	}, nil
}

type StreamEvent struct {
	Event string
	Data  string
}

type StreamChatFunc func(ctx context.Context, event StreamEvent) bool

// StreamConnectFunc is invoked by StreamChatWithConnect after the connection/fallback
// decision succeeds but before the first event is read. It receives the winning route
// and fallback count so callers can set response headers that depend on the chosen route
// (e.g. x-crosslink-fallback-*), which must precede the streamed body.
type StreamConnectFunc func(route *router.RouteResult, fallbackCount int)

// StreamChat streams a chat completion, invoking fn for each translated event.
// Backward-compatible entry point (onConnect is nil). New callers that need to set
// route-dependent response headers should use StreamChatWithConnect.
func (s *GatewayService) StreamChat(ctx context.Context, req *domain.AnthropicRequest, fn StreamChatFunc, sessionID string, orgID int64) (*StreamResult, error) {
	return s.StreamChatWithConnect(ctx, req, fn, nil, sessionID, orgID)
}

// StreamChatWithConnect is StreamChat with an onConnect callback fired once the
// connection (and any fallback) has settled, before streaming begins.
func (s *GatewayService) StreamChatWithConnect(ctx context.Context, req *domain.AnthropicRequest, fn StreamChatFunc, onConnect StreamConnectFunc, sessionID string, orgID int64) (*StreamResult, error) {
	start := time.Now()

	routes, err := s.resolver.Resolve(ctx, req.Model, orgID)
	if err != nil {
		return nil, fmt.Errorf("resolve route: %w", err)
	}

	routes = ExpandFallbackRoutes(ctx, s.resolver, routes, orgID)

	// P3 modality gate — same placement rule as Chat (design §5.2).
	if gated, gerr := gateRoutesForModality(routes, "text"); gerr != nil {
		return nil, &RouteError{Inner: gerr, Model: req.Model}
	} else {
		routes = gated
	}

	openaiReq, err := translator.AnthropicToOpenAI(req, "")
	if err != nil {
		return nil, fmt.Errorf("translate request: %w", err)
	}
	openaiReq.Stream = true
	openaiReq.StreamOptions = &domain.StreamOptions{IncludeUsage: true}

	// output_config eligibility — same placement rule as Chat (checklist §6.1).
	routes, effortSkips := FilterEffortEligibleRoutes(routes, openaiReq.Extensions)

	config := ResolveFallbackConfig(routes)
	engine := NewFallbackEngine(s.health, config)
	engine.SetClassifier(s.classifier)
	var totalRetries int
	// M0 audit: strip batches per attempt (mirror of the non-stream path).
	var stripBatches [][]upstream.ParamStrip

	result := engine.ExecuteStream(ctx, routes, func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		reqCopy := *openaiReq
		reqCopy.Model = route.ProviderModel
		// M3 §1.3: the shallow struct copy shares the envelope pointer — clone
		// it so a candidate that mutates extensions (per-candidate application
		// lands later) can never leak into the sibling candidate.
		reqCopy.Extensions = reqCopy.Extensions.Clone()
		// M3.2 execution half: apply the route's request_overrides (admin
		// wins) and gate client-carried dialect params by allowed_extensions —
		// on the clone, per candidate.
		ApplyRouteRequestOverrides(&reqCopy, route)
		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		if s.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := AcquireDispatchGuard(ctx, s.guardRDB, pn, route.ProviderModel, GuardrailConfig{
					Concurrency: conc, RPM: rpm, OnExceed: BindGuardExceed(s.guardExceed, orgID, pn, route.ProviderModel),
				})
				defer release()
			}
		}
		if s.activeTracker != nil {
			s.activeTracker.Incr(ctx, pn)
		}
		retryCfg := route.RetryConfig
		if len(routes) > 1 {
			retryCfg.NumRetries = 0
		}
		var ch <-chan domain.SSEChunk
		var attemptStrips []upstream.ParamStrip
		rr := provider.WithRetry(ctx, retryCfg, s.budget, func(attemptCtx context.Context) error {
			attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
			attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
			attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
			attemptCtx = upstream.WithStripSink(attemptCtx, &attemptStrips)
			var callErr error
			ch, callErr = route.Provider.StreamChat(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
			return callErr
		})
		stripBatches = append(stripBatches, attemptStrips)
		totalRetries += rr.RetriesUsed
		if s.activeTracker != nil {
			s.activeTracker.Decr(ctx, pn)
		}
		if s.guardRDB != nil {
			RecordDispatchOutcome(context.Background(), s.guardRDB, pn, route.ProviderModel, rr.Err)
		}
		if rr.Err != nil {
			return nil, rr.Err
		}
		return ch, nil
	})
	AttachStripsToAttempts(result.Attempts, stripBatches)
	result.Attempts = append(effortSkips, result.Attempts...)

	if result.FinalError != nil {
		route := LastAttemptRoute(result, routes)
		if route != nil {
			return nil, &RouteError{Route: route, Inner: result.FinalError, Model: req.Model, FallbackCount: result.FallbackCount, RetryCount: totalRetries, Attempts: result.Attempts, PlanOverflow: result.PlanOverflow, PlanOverflowFromProviderID: result.PlanOverflowFromProviderID}
		}
		return nil, fmt.Errorf("all providers failed for model %s: %w", req.Model, result.FinalError)
	}

	ch := result.StreamCh
	route := result.Route
	if result.CancelStream != nil {
		defer result.CancelStream()
	}

	// Surface the winning route + fallback count before any event is read, so callers
	// can set response headers that depend on the chosen route.
	if onConnect != nil {
		onConnect(route, result.FallbackCount)
	}

	messageID := translator.GenerateMessageID()
	inputEstimate := estimateInputTokens(openaiReq)
	st := translator.NewStreamTranslator(messageID, req.Model, inputEstimate)

	stopped := false
	// sawDone tracks whether the provider reported a clean stream terminal
	// (SSEChunk.Done). Its absence after the channel closes means a mid-stream
	// truncation, which must reach the client as a structured error — not be
	// closed out as a normal completion.
	sawDone := false
loop:
	for sseChunk := range ch {
		if sseChunk.Done {
			sawDone = true
		}
		events := st.TranslateChunk(sseChunk)
		for _, event := range events {
			if !fn(ctx, StreamEvent{Event: event.Event, Data: string(event.Data)}) {
				stopped = true
				break loop
			}
		}
	}

	if !stopped {
		disconnectEvents := st.OnProviderDisconnect(sawDone)
		for _, event := range disconnectEvents {
			fn(ctx, StreamEvent{Event: event.Event, Data: string(event.Data)})
		}
	}

	latency := time.Since(start).Milliseconds()
	providerName := route.Provider.Name()
	slog.Info("stream completed",
		"model", req.Model,
		"provider", providerName,
		"provider_model", route.ProviderModel,
		"latency_ms", latency,
		"input_tokens", st.InputTokens(),
		"output_tokens", st.OutputTokens(),
	)

	if s.latencySvc != nil {
		s.latencySvc.RecordLatency(ctx, providerName, latency)
	}
	SettlePlanAccount(ctx, route, st.InputTokens()+st.OutputTokens())
	route.Reprice(st.InputTokens())
	return &StreamResult{
		InputTokens:                st.InputTokens(),
		OutputTokens:               st.OutputTokens(),
		UsageFromUpstr:             st.UsageSeen(),
		UsageEstimated:             st.TokensEstimated(),
		TerminalSeen:               sawDone && !stopped,
		LatencyMs:                  latency,
		ProviderName:               providerName,
		ProviderID:                 route.ProviderRow.ID,
		ModelUsed:                  route.ProviderModel,
		InputPrice:                 route.InputPrice,
		OutputPrice:                route.OutputPrice,
		PricingDetail:              route.PricingDetail(st.InputTokens()),
		Attempts:                   result.Attempts,
		FallbackCount:              result.FallbackCount,
		RetryCount:                 totalRetries,
		ReasoningTokens:            st.ReasoningTokens(),
		CacheReadTokens:            st.CacheReadTokens(),
		CacheCreationTokens:        st.CacheCreationTokens(),
		CacheCreation1hTokens:      st.CacheCreation1hTokens(),
		EngineCacheCreatedTokens:   st.CreatedCacheTokens(),
		CachePricing:               CachePricingOf(DefaultCachePricing("anthropic"), route.ExtraConfig),
		ProviderAccountID:          route.AccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                route.AffinityHit,
	}, nil
}

// estimateInputTokens returns a rough token count from the OpenAI request messages.
func estimateInputTokens(req *domain.OpenAIRequest) int {
	n := 0
	for _, msg := range req.Messages {
		// ContentText already covers tool results (a tool message's string
		// content): counting that content again for role=tool double-counted it.
		n += token.Estimate(domain.ContentText(msg.Content))
		// Replayed reasoning is input the upstream reads as well.
		n += token.Estimate(msg.ReasoningText())
		for _, tc := range msg.ToolCalls {
			n += token.Estimate(tc.Function.Name) + token.Estimate(tc.Function.Arguments)
		}
	}
	return n
}

// EstimateChatInputTokens is estimateInputTokens for the callers outside this
// package: the gateway's estimate of a chat request's input tokens — the seed
// its stream translator starts from, and what a turn the upstream reported no
// usage for is booked on. The console's playground books its own such turns on
// the same estimate.
func EstimateChatInputTokens(req *domain.OpenAIRequest) int {
	if req == nil {
		return 0
	}
	return estimateInputTokens(req)
}

type StreamResult struct {
	InputTokens    int
	OutputTokens   int
	UsageFromUpstr bool // InputTokens is real upstream usage, not the seed estimate
	UsageEstimated bool // at least one count is the gateway's estimate (ChatResult.UsageEstimated)
	TerminalSeen   bool // the upstream ended the stream with its terminal marker, every event handed to the caller; false for a stream that broke off or that the caller stopped pulling (usage_logs.stream_end)
	LatencyMs      int64
	ProviderName   string
	ProviderID     int64
	ModelUsed      string
	InputPrice     float64
	OutputPrice    float64
	// PricingDetail is the ledger record behind InputPrice / OutputPrice
	// (router.RouteResult); nil = the mapping's list prices.
	PricingDetail   []byte
	FallbackCount   int
	RetryCount      int
	ReasoningTokens int
	CacheReadTokens int
	// CacheCreationTokens: Anthropic prompt-cache write tokens; included in
	// InputTokens. Priced by the handler under CachePricing.
	CacheCreationTokens int
	// CacheCreation1hTokens is the subset of CacheCreationTokens written with
	// the 1-hour TTL (it takes the 1h write premium); 0 without a TTL split.
	CacheCreation1hTokens int
	// EngineCacheCreatedTokens is what the self-hosted engine's KV prefix
	// cache wrote (vLLM created_cache_tokens). Recorded, never priced.
	EngineCacheCreatedTokens int
	// CachePricing is the executed mapping's prompt-cache pricing: the
	// Anthropic-inbound default with the mapping's extra_config overrides
	// applied, so the handler bills the route that actually served.
	CachePricing CachePricing
	// Attempts carries the fallback timeline (incl. M0 ParamStrips audit
	// records) on SUCCESS too — the default-value strip happens on clean
	// requests, so the usage row needs the timeline beyond the error path.
	Attempts []FallbackAttempt
	// Plan-pool attribution of the serving route; see ChatResult.
	ProviderAccountID          int64
	PlanOverflow               bool
	PlanOverflowFromProviderID int64
	AffinityHit                bool
}

// cacheCreation1hTokens reads the 1-hour share of an Anthropic TTL split.
func cacheCreation1hTokens(split *domain.AnthropicCacheCreation) int {
	if split == nil {
		return 0
	}
	return split.Ephemeral1hInputTokens
}

type RouteError struct {
	Route         *router.RouteResult
	Inner         error
	Model         string
	FallbackCount int
	RetryCount    int
	// Attempts is the per-provider attempt timeline from the fallback engine,
	// persisted in the usage log (error observability L2).
	Attempts []FallbackAttempt
	// PlanOverflow: the request started in a plan pool and had been let into
	// pay-as-you-go territory before it failed.
	PlanOverflow               bool
	PlanOverflowFromProviderID int64
}

func (e *RouteError) Error() string {
	return fmt.Sprintf("all providers failed for model %s: %v", e.Model, e.Inner)
}

func (e *RouteError) Unwrap() error {
	return e.Inner
}

func extractReasoningTokens(d *domain.CompletionTokensDetails) int {
	if d != nil {
		return d.ReasoningTokens
	}
	return 0
}
