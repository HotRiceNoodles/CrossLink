package handler

import (
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

// publishNonStreamUsage puts what the upstream generated for a /v1/messages
// response on the request context — the tokens, the prices and the cost —
// which is what the budget and the TPM counter settle from. A response that is
// delivered and one the guardrail refuses are booked the same way: the upstream
// generated and billed both.
func publishNonStreamUsage(c *gin.Context, result *service.ChatResult) service.CacheCost {
	c.Set("provider", result.ProviderName)
	c.Set("input_tokens", result.InputTokens)
	c.Set("output_tokens", result.OutputTokens)
	c.Set("input_price", result.InputPrice)
	c.Set("output_price", result.OutputPrice)
	// The list prices behind them, for the response cache's snapshot.
	publishRecordListPrices(c, result.PricingDetail)
	// Stash for the debug recorder (internal/debug reads these keys off the context).
	c.Set("cache_read_tokens", result.CacheReadTokens)
	c.Set("cache_creation_tokens", result.CacheCreationTokens)
	c.Set("cache_creation_1h_tokens", result.CacheCreation1hTokens)
	// Cache-aware cost so the usage row and ReportBudgetUsage agree (the budget
	// middleware prefers the precomputed "cost" context value).
	cc := result.CachePricing.CostWithTTL(result.InputTokens, result.OutputTokens,
		result.CacheReadTokens, result.CacheCreationTokens, result.CacheCreation1hTokens, result.InputPrice, result.OutputPrice)
	c.Set("cost", cc.Cost)
	// The pricing behind the cost, for the response cache's snapshot: a HIT of
	// this answer gives its prompt-cache tokens the same pricing.
	middleware.PublishCachePricing(c, result.CachePricing)
	return cc
}

// refuseNonStream answers a /v1/messages response the guardrail refused and
// books what the upstream generated for it (see guardrailRejection).
func (h *AnthropicHandler) refuseNonStream(c *gin.Context, req *domain.AnthropicRequest, result *service.ChatResult, start time.Time, sessionID string, rej guardrailRejection) {
	cc := publishNonStreamUsage(c, result)
	c.Set("usage_logged", true)
	c.JSON(rej.status, gin.H{"type": "error", "error": gin.H{"type": rej.kind, "message": rej.message}})

	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	entry := &service.UsageEntry{
		GinRequestID:               c.GetString("request_id"),
		RouteType:                  "anthropic",
		ModelRequested:             req.Model,
		ModelUsed:                  result.ModelUsed,
		ProviderID:                 result.ProviderID,
		ProviderAccountID:          result.ProviderAccountID,
		PlanOverflow:               result.PlanOverflow,
		PlanOverflowFromProviderID: result.PlanOverflowFromProviderID,
		AffinityHit:                result.AffinityHit,
		APIKeyID:                   apiKeyID,
		TeamID:                     teamID,
		OrgID:                      c.GetInt64("org_id"),
		InputTokens:                result.InputTokens,
		OutputTokens:               result.OutputTokens,
		InputPrice:                 result.InputPrice,
		OutputPrice:                result.OutputPrice,
		PricingDetail:              datatypes.JSON(result.PricingDetail),
		LatencyMs:                  time.Since(start).Milliseconds(),
		Attempts:                   attemptsJSON(result.Attempts),
		FallbackCount:              result.FallbackCount,
		RetryCount:                 result.RetryCount,
		ReasoningTokens:            result.ReasoningTokens,
		CacheReadTokens:            result.CacheReadTokens,
		CacheCreationTokens:        result.CacheCreationTokens,
		CacheCreation1hTokens:      result.CacheCreation1hTokens,
		EngineCacheCreatedTokens:   result.EngineCacheCreatedTokens,
		SessionID:                  sessionID,
		TemplateID:                 readTemplateID(c),
		PriceMultiplier:            readPriceMultiplier(c),
		PrecomputedCost:            cc.Cost,
		CacheDiscount:              &cc.Discount,
		PricingInputs:              service.TokenPricingInputs(result.CachePricing, 1),
	}
	rej.markRefused(entry)
	submitAttributedUsage(h.usageSvc, c, entry, nil)
}
