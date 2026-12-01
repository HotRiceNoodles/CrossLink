package admin

import (
	"encoding/json"

	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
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
	measured                  bool
	inputTokens, outputTokens int
	cacheRead, cacheCreation  int
	reasoningTokens           int
	billing                   service.ResponsesBilling
}

// playgroundUsageExtra is the Responses observability the gateway's usage row
// carries besides the cost; nil for the chat paths.
type playgroundUsageExtra struct {
	ReasoningTokens int
	ServiceTier     string
	ToolsUsed       datatypes.JSON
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
	billing := u.billing
	if pgRouteSupportsResponses(route) {
		billing.ServiceTier, billing.Requested = service.ResponsesRequestBilling(rawBody)
	}
	cost, discount := service.ResponsesSettlement(&billing, service.ParseResponsesPricing(route.ExtraConfig),
		u.inputTokens, u.outputTokens, u.cacheRead, u.cacheCreation, route.InputPrice, route.OutputPrice,
		service.CachePricingOf(service.DefaultCachePricing("responses"), route.ExtraConfig))
	// Same shape the gateway row's tools_used column carries.
	tools, _ := json.Marshal(struct {
		service.ResponsesBilling
		Cost *service.ResponsesCost `json:"cost,omitempty"`
	}{ResponsesBilling: billing, Cost: &cost})
	c.Set("cost", cost.TotalCost)
	return &service.CacheCost{Full: cost.TokenCost + discount, Cost: cost.TotalCost, Discount: discount},
		&playgroundUsageExtra{ReasoningTokens: u.reasoningTokens, ServiceTier: billing.ServiceTier, ToolsUsed: tools}
}
