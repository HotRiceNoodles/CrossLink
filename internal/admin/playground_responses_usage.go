package admin

import (
	"encoding/json"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

// The playground's Responses paths bill exactly like the gateway's /v1/responses
// handler: the upstream's usage (tokens, prompt-cache reads, reasoning), the
// mapping's prompt-cache pricing and — for a raw passthrough, whose request body
// the upstream did receive — the service tier and the builtin tool prices, all
// through the shared service.ResponsesSettlement. A translation (3B) drops the
// tier and the tools on the way up, so it records neither, as in the gateway.

// pgResponsesUsage is what a playground Responses path captured about the
// upstream's usage for one request. measured is false when no usage was seen
// (nothing came back, a stream was cut before its terminal event): the row is
// then written without token counts, as this path always has.
type pgResponsesUsage struct {
	measured bool
	// estimated says the counts are the gateway's estimate, not numbers the
	// upstream reported (pgEstimatedUsage): the row is marked as one.
	estimated                                 bool
	inputTokens, outputTokens                 int
	cacheRead, cacheCreation, cacheCreation1h int
	reasoningTokens                           int
	// engineCacheCreated is what the engine's KV prefix cache wrote (vLLM
	// created_cache_tokens); read on the translated paths, where the upstream
	// speaks chat completions. Recorded, never priced.
	engineCacheCreated int
	billing            service.ResponsesBilling
}

// playgroundUsageExtra is the Responses observability the gateway's usage row
// carries besides the cost; nil for the chat paths.
type playgroundUsageExtra struct {
	ReasoningTokens       int
	CacheCreation1hTokens int
	ServiceTier           string
	ToolsUsed             datatypes.JSON
	// EngineCacheCreatedTokens rides the chat paths too (see logUsage).
	EngineCacheCreatedTokens int
	// TokensEstimated marks a row whose token counts are the gateway's
	// estimate, as model.UsageLog.TokensEstimated says.
	TokensEstimated bool
	// PricingInputs is how priceResponsesUsage priced the row, for its
	// billing lines; nil on the chat paths.
	PricingInputs *service.PricingInputs
}

type pgResponsesUsageJSON struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// Prompt-cache reads are part of the input, reasoning of the output.
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// pgResponsesUsageFromPayload reads the usage and the executed tool types out
// of a completed Responses object: the non-stream result body (usage at the
// top level) or the response.completed SSE event (nested under "response").
func pgResponsesUsageFromPayload(payload []byte) (pgResponsesUsage, bool) {
	if len(payload) == 0 {
		return pgResponsesUsage{}, false
	}
	var v struct {
		Usage    *pgResponsesUsageJSON `json:"usage"`
		Response struct {
			Usage *pgResponsesUsageJSON `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(payload, &v) != nil {
		return pgResponsesUsage{}, false
	}
	u := v.Usage
	if u == nil {
		u = v.Response.Usage // completed-event nesting
	}
	if u == nil {
		return pgResponsesUsage{}, false
	}
	usage := pgResponsesUsage{measured: true, inputTokens: u.InputTokens, outputTokens: u.OutputTokens}
	if u.InputTokensDetails != nil {
		usage.cacheRead = u.InputTokensDetails.CachedTokens
	}
	if u.OutputTokensDetails != nil {
		usage.reasoningTokens = u.OutputTokensDetails.ReasoningTokens
	}
	usage.billing.Executed = service.ResponsesExecutedTools(payload)
	return usage, true
}

// pgResponsesUsageFromTranslated reads the usage of a 3B-translated response
// straight off the typed struct. Re-parsing the marshaled body would lose
// cache_creation_tokens (an internal-only field, json:"-") and thereby bill
// Anthropic-protocol cache writes as free on the translated path.
func pgResponsesUsageFromTranslated(r *domain.ResponsesResponse, body []byte) pgResponsesUsage {
	usage := pgResponsesUsage{measured: true,
		inputTokens:        r.Usage.InputTokens,
		outputTokens:       r.Usage.OutputTokens,
		cacheCreation:      r.Usage.CacheCreationTokens,
		cacheCreation1h:    r.Usage.CacheCreation1hTokens,
		engineCacheCreated: r.Usage.EngineCacheCreatedTokens,
		reasoningTokens:    0,
	}
	if r.Usage.InputTokensDetails != nil {
		usage.cacheRead = r.Usage.InputTokensDetails.CachedTokens
	}
	if r.Usage.OutputTokensDetails != nil {
		usage.reasoningTokens = r.Usage.OutputTokensDetails.ReasoningTokens
	}
	usage.billing.Executed = service.ResponsesExecutedTools(body)
	return usage
}

// pgResponsesUsageFromChunkUsage reads the usage a 3B-translated stream
// captured from the chat upstream's OpenAI-shaped usage frames.
func pgResponsesUsageFromChunkUsage(u *domain.OpenAIChunkUsage) pgResponsesUsage {
	if u == nil {
		return pgResponsesUsage{}
	}
	usage := pgResponsesUsage{measured: true,
		inputTokens:        u.PromptTokens,
		outputTokens:       u.CompletionTokens,
		cacheRead:          u.CacheReadTokens(),
		cacheCreation:      u.CacheCreationTokens,
		cacheCreation1h:    u.CacheCreation1hTokens(),
		engineCacheCreated: u.CreatedCacheTokens(),
		reasoningTokens:    0,
	}
	if u.CompletionTokensDetails != nil {
		usage.reasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	return usage
}

// pgNonStreamUsage is the usage of a non-stream Responses answer: what the
// upstream reported or, where it reported none (or a bare zero), an estimate —
// the input from the request, the output from the answer's text — as the
// gateway's /v1/responses books a turn it has no usage for. A row that reads
// like a measured zero would bill a turn the upstream did run at nothing.
func pgNonStreamUsage(usage pgResponsesUsage, req *PlaygroundResponsesRequest, body []byte) pgResponsesUsage {
	if usage.measured && (usage.inputTokens != 0 || usage.outputTokens != 0) {
		return usage
	}
	var output token.Tally
	output.Add(pgExtractResponsesText(body))
	return pgEstimatedUsage(req, &output)
}

// responsesCompletedKey holds the terminal response.completed payload a
// passthrough stream (3A) relay saw: the relay copies bytes through without
// deserializing, so this is the one place its usage can be read from.
const responsesCompletedKey = "pg_responses_completed"

// priceResponsesUsage settles captured usage under the mapping's pricing. It
// returns the cost for the usage row (nil when nothing was measured) and the
// billing observability, and hands the total to the admin budget middleware,
// which reads it off the context after the handler returns. The route decides
// the billing shape the same way the gateway does: a passthrough forwarded the
// request body verbatim, so the upstream saw its service tier and tools; a
// translation dropped both.
func priceResponsesUsage(c *gin.Context, rawBody []byte, route *router.RouteResult, u pgResponsesUsage) (*service.CacheCost, *playgroundUsageExtra) {
	if !u.measured {
		return nil, nil
	}
	// A pricing rule's context tier is chosen at routing on an estimate of the
	// prompt, which a playground request carries none of: re-run it with the
	// tokens the upstream reported, as the gateway's /v1/responses does.
	route.Reprice(u.inputTokens)
	billing := u.billing
	if pgRouteSupportsResponses(route) {
		billing.ServiceTier, billing.Requested = service.ResponsesRequestBilling(rawBody)
	}
	pricingRules := service.ParseResponsesPricing(route.ExtraConfig)
	cachePricing := service.CachePricingOf(service.DefaultCachePricing("responses"), route.ExtraConfig)
	cost, discount := service.ResponsesSettlementWithTTL(&billing, pricingRules,
		u.inputTokens, u.outputTokens, u.cacheRead, u.cacheCreation, u.cacheCreation1h, route.InputPrice, route.OutputPrice, cachePricing)
	// Same shape the gateway row's tools_used column carries.
	tools, _ := json.Marshal(struct {
		service.ResponsesBilling
		Cost *service.ResponsesCost `json:"cost,omitempty"`
	}{ResponsesBilling: billing, Cost: &cost})
	c.Set("cost", cost.TotalCost)
	return &service.CacheCost{Full: cost.TokenCost*cost.TierMult + discount, Cost: cost.TotalCost, Discount: discount},
		&playgroundUsageExtra{ReasoningTokens: u.reasoningTokens, CacheCreation1hTokens: u.cacheCreation1h, ServiceTier: billing.ServiceTier, ToolsUsed: tools,
			EngineCacheCreatedTokens: u.engineCacheCreated,
			TokensEstimated:          u.estimated,
			// The settlement's own inputs, for the billing lines.
			PricingInputs: service.TokenPricingInputs(cachePricing, cost.TierMult).
				WithTools(service.BuiltinToolFees(billing.Executed, pricingRules.ToolPrices))}
}
