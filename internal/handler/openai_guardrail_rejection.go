package handler

import (
	"encoding/json"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

// openAINonStreamUsage is what a non-stream chat completion consumed, as the
// ledger row and the budget settle on it.
type openAINonStreamUsage struct {
	inputTokens, outputTokens int
	// inputFromEstimate / outputFromEstimate: the count is the gateway's, not
	// the upstream's.
	inputFromEstimate                         bool
	outputFromEstimate                        bool
	reasoningTokens                           int
	cacheRead, cacheCreation, cacheCreation1h int
	engineCacheCreated                        int
	// cache is the prompt-cache pricing cc was computed under; the billing
	// lines need it to split the cost.
	cache service.CachePricing
	cc    service.CacheCost
	// serviceTier is the tier the answer was served at, tierMult the
	// mapping's price for it: the cost and the cache discount are scaled by
	// it, as the /v1/responses path scales them (service.ResponsesSettlement).
	serviceTier string
	tierMult    float64
}

// cost is the token cost at the tier's price: what the usage row and the
// budget settle book.
func (u *openAINonStreamUsage) cost() float64 { return u.cc.Cost * u.tierMult }

// discount is the prompt-cache discount at the tier's price.
func (u *openAINonStreamUsage) discount() float64 { return u.cc.Discount * u.tierMult }

// estimated: at least one of the token counts is the gateway's estimate (see
// model.UsageLog.TokensEstimated).
func (u *openAINonStreamUsage) estimated() bool { return u.inputFromEstimate || u.outputFromEstimate }

// pricingInputs is what the usage entry carries for its billing lines
// (service.BuildBillingLines): the cache pricing and the service tier the
// cost was computed under.
func (u *openAINonStreamUsage) pricingInputs() *service.PricingInputs {
	return service.TokenPricingInputs(u.cache, u.tierMult)
}

// servedTier is the service tier a chat answer was served at: the one the
// upstream reports on the answer, and, when it reports none, the one the
// client asked for.
func servedTier(reported string, req *domain.OpenAIRequest) string {
	if reported != "" {
		return reported
	}
	if ext := req.Extensions; ext != nil {
		if raw, ok := ext.RawParams["service_tier"]; ok {
			var asked string
			if json.Unmarshal(raw, &asked) == nil {
				return asked
			}
		}
	}
	return ""
}

// settleNonStreamUsage books on the request context what the upstream generated
// for a non-stream response — the tokens, the prices and the cost — which is
// what the budget, the TPM counter and the plan account settle from. A response
// that is delivered and one the guardrail refuses are booked the same way: the
// upstream generated and billed both.
//
// The numbers are the upstream's; for whichever it left at zero, an estimate of
// the request and of what came back — the stream path books the same way. A
// response the upstream answered without usage used to be booked 0/0: free to
// the key, the team and every budget.
func (h *OpenAIHandler) settleNonStreamUsage(c *gin.Context, req *domain.OpenAIRequest, route *router.RouteResult, resp *domain.OpenAIResponse) openAINonStreamUsage {
	u := openAINonStreamUsage{
		inputTokens:        resp.Usage.PromptTokens,
		outputTokens:       resp.Usage.CompletionTokens,
		reasoningTokens:    extractReasoningTokens(resp.Usage.CompletionTokensDetails),
		cacheRead:          domain.CacheReadTokensOf(resp.Usage.PromptTokensDetails, resp.Usage.PromptCacheHitTokens),
		cacheCreation:      resp.Usage.CacheCreationTokens,
		cacheCreation1h:    resp.Usage.CacheCreation1hTokens(),
		engineCacheCreated: resp.Usage.CreatedCacheTokens(),
	}
	if u.inputTokens == 0 {
		u.inputTokens = estimateOpenAIInputTokens(req)
		u.inputFromEstimate = true
	}
	if u.outputTokens == 0 {
		u.outputTokens = domain.EstimateOutputTokens(resp)
		u.outputFromEstimate = true
	}
	route.Reprice(u.inputTokens)
	c.Set("input_tokens", u.inputTokens)
	c.Set("output_tokens", u.outputTokens)
	c.Set("input_price", route.InputPrice)
	c.Set("output_price", route.OutputPrice)
	// The list prices behind them, for the response cache's snapshot.
	publishRouteListPrices(c, route)
	// Stash for the debug recorder (internal/debug reads these keys off the context).
	c.Set("cache_read_tokens", u.cacheRead)
	c.Set("cache_creation_tokens", u.cacheCreation)
	c.Set("cache_creation_1h_tokens", u.cacheCreation1h)
	// Prompt-cache pricing (mapping extra_config; no adjustment unless the
	// mapping opts in). The precomputed "cost" keeps the usage row and
	// ReportBudgetUsage on the same number, as the /v1/messages path does.
	u.cache = service.CachePricingOf(service.DefaultCachePricing("openai"), route.ExtraConfig)
	// The pricing behind the cost, for the response cache's snapshot: a HIT of
	// this answer gives its prompt-cache tokens the same pricing.
	middleware.PublishCachePricing(c, u.cache)
	u.cc = u.cache.CostWithTTL(
		u.inputTokens, u.outputTokens, u.cacheRead, u.cacheCreation, u.cacheCreation1h, route.InputPrice, route.OutputPrice)
	u.serviceTier = servedTier(resp.ServiceTier, req)
	u.tierMult = service.TierMultiplier(service.ParseResponsesPricing(route.ExtraConfig), u.serviceTier)
	c.Set("cost", u.cost())
	settlePlanAccount(c, route, u.inputTokens+u.outputTokens)
	return u
}

// refuseNonStream answers a non-stream response the guardrail refused and books
// what the upstream generated for it (see guardrailRejection).
func (h *OpenAIHandler) refuseNonStream(c *gin.Context, req *domain.OpenAIRequest, route *router.RouteResult, result *service.FallbackResult,
	resp *domain.OpenAIResponse, start time.Time, sessionID string, retryCount int, rej guardrailRejection) {
	u := h.settleNonStreamUsage(c, req, route, resp)
	// The refusal's row is written below, with what the upstream generated. Said
	// here, the usage middleware does not add its own "failed request" row for
	// the same status — it used to, and a refused request counted twice.
	c.Set("usage_logged", true)
	c.JSON(rej.status, gin.H{"error": gin.H{"type": rej.kind, "message": rej.message}})

	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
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
		OrgID:                      c.GetInt64("org_id"),
		InputTokens:                u.inputTokens,
		OutputTokens:               u.outputTokens,
		InputPrice:                 route.InputPrice,
		OutputPrice:                route.OutputPrice,
		PricingDetail:              datatypes.JSON(route.PricingDetail(u.inputTokens)),
		LatencyMs:                  time.Since(start).Milliseconds(),
		Attempts:                   attemptsJSON(result.Attempts),
		FallbackCount:              result.FallbackCount,
		RetryCount:                 retryCount,
		ReasoningTokens:            u.reasoningTokens,
		CacheReadTokens:            u.cacheRead,
		CacheCreationTokens:        u.cacheCreation,
		CacheCreation1hTokens:      u.cacheCreation1h,
		EngineCacheCreatedTokens:   u.engineCacheCreated,
		ServiceTier:                u.serviceTier,
		CacheDiscount:              costPtr(u.discount()),
		PrecomputedCost:            u.cost(),
		PricingInputs:              u.pricingInputs(),
		SessionID:                  sessionID,
		TemplateID:                 readTemplateID(c),
		PriceMultiplier:            readPriceMultiplier(c),
		TokensEstimated:            u.estimated(),
	}
	rej.markRefused(entry)
	submitAttributedUsage(h.usageSvc, c, entry, nil)
}

// costPtr is a float64 value as the usage entry's optional fields take it.
func costPtr(v float64) *float64 { return &v }
