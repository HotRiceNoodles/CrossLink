package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Fixture: 1000 in / 50 out at 0.01 / 0.02 per 1K, 600 of the input read from the prompt cache at 0.5x.
//
//	token cost = 400×0.01/1000 + 600×0.01/1000×0.5 + 50×0.02/1000 = 0.008
//	list cost  = 1000×0.01/1000 + 50×0.02/1000                 = 0.011  → discount 0.003
var (
	responsesPricingFixture = CachePricing{ReadDiscount: 0.5}
	responsesToolPrices     = ResponsesPricing{ServiceTierMultipliers: map[string]float64{"priority": 1.5}, ToolPrices: map[string]float64{"web_search_call": 10}}
)

func settleResponses(billing *ResponsesBilling, pricing ResponsesPricing) (ResponsesCost, float64) {
	cost, discount := ResponsesSettlement(billing, pricing, 1000, 50, 600, 0, 0.01, 0.02, responsesPricingFixture)
	return cost, discount
}

func TestResponsesSettlement_TokenCostAndCacheDiscount(t *testing.T) {
	t.Parallel()
	cost, discount := settleResponses(nil, ResponsesPricing{})
	assert.InDelta(t, 0.008, cost.TokenCost, 1e-12)
	assert.InDelta(t, 1.0, cost.TierMult, 1e-12)
	assert.Zero(t, cost.ToolCost)
	assert.InDelta(t, 0.008, cost.TotalCost, 1e-12)
	assert.InDelta(t, 0.003, discount, 1e-12)
}

func TestResponsesSettlement_TierScalesTokensAndDiscountNotTools(t *testing.T) {
	t.Parallel()
	cost, discount := settleResponses(&ResponsesBilling{ServiceTier: "priority"}, responsesToolPrices)
	assert.InDelta(t, 1.5, cost.TierMult, 1e-12)
	assert.InDelta(t, 0.008, cost.TokenCost, 1e-12, "the breakdown keeps the un-scaled token cost")
	assert.InDelta(t, 0.012, cost.TotalCost, 1e-12)
	assert.InDelta(t, 0.0045, discount, 1e-12, "the discount rides the tier")

	// Tool prices are flat per executed type (ResponsesExecutedTools hands the
	// types over deduplicated): added after the tier, never scaled by it.
	cost, discount = settleResponses(&ResponsesBilling{ServiceTier: "priority", Executed: []string{"web_search_call"}}, responsesToolPrices)
	assert.InDelta(t, 10.0, cost.ToolCost, 1e-12)
	assert.InDelta(t, 10.012, cost.TotalCost, 1e-12)
	assert.InDelta(t, 0.0045, discount, 1e-12, "tools are excluded from the discount")

	// Requested but not executed: nothing to pay.
	cost, _ = settleResponses(&ResponsesBilling{Requested: []string{"web_search_call"}}, responsesToolPrices)
	assert.Zero(t, cost.ToolCost)
}

func TestResponsesSettlement_UnconfiguredIsNeutral(t *testing.T) {
	t.Parallel()
	cost, discount := settleResponses(&ResponsesBilling{ServiceTier: "flex", Executed: []string{"file_search_call"}}, responsesToolPrices)
	assert.InDelta(t, 1.0, cost.TierMult, 1e-12, "an unknown tier has no multiplier")
	assert.Zero(t, cost.ToolCost, "an unpriced tool is free")
	assert.InDelta(t, 0.008, cost.TotalCost, 1e-12)
	assert.InDelta(t, 0.003, discount, 1e-12)
}

func TestParseResponsesPricing(t *testing.T) {
	t.Parallel()
	assert.Equal(t, ResponsesPricing{}, ParseResponsesPricing(nil))
	assert.Equal(t, ResponsesPricing{}, ParseResponsesPricing(json.RawMessage("not json")))

	p := ParseResponsesPricing(json.RawMessage(`{"supports_responses":true,"service_tier_multipliers":{"priority":1.5},"tool_prices":{"web_search_call":10}}`))
	assert.Equal(t, map[string]float64{"priority": 1.5}, p.ServiceTierMultipliers)
	assert.Equal(t, map[string]float64{"web_search_call": 10}, p.ToolPrices)
}

func TestResponsesRequestBilling(t *testing.T) {
	t.Parallel()
	tier, requested := ResponsesRequestBilling([]byte(`{"model":"m","input":"hi","service_tier":"priority",
		"tools":[{"type":"function","name":"f"},{"type":"web_search_call"},{"type":"function"},{"type":"web_search_call"}]}`))
	assert.Equal(t, "priority", tier)
	assert.Equal(t, []string{"web_search_call"}, requested, "function tools carry no per-call price; types are deduplicated")

	tier, requested = ResponsesRequestBilling([]byte(`{"model":"m","input":"hi"}`))
	assert.Empty(t, tier)
	assert.Nil(t, requested)
	tier, requested = ResponsesRequestBilling(nil)
	assert.Empty(t, tier)
	assert.Nil(t, requested)
	tier, requested = ResponsesRequestBilling([]byte(`{broken`))
	assert.Empty(t, tier)
	assert.Nil(t, requested)
}

func TestResponsesExecutedTools(t *testing.T) {
	t.Parallel()
	// Non-stream result body: output items at the top level.
	assert.Equal(t, []string{"web_search_call", "file_search_call"}, ResponsesExecutedTools([]byte(`{"output":[
		{"type":"reasoning"},{"type":"web_search_call"},{"type":"message"},{"type":"file_search_call"},{"type":"web_search_call"}]}`)))

	// response.completed SSE event: the object nests under "response".
	assert.Equal(t, []string{"computer_call"}, ResponsesExecutedTools([]byte(`{"type":"response.completed","response":{
		"output":[{"type":"message"},{"type":"computer_call"}]}}`)))

	assert.Nil(t, ResponsesExecutedTools([]byte(`{"type":"response.created","response":{"output":[]}}`)))
	assert.Nil(t, ResponsesExecutedTools([]byte(`{"output":[{"type":"message"}]}`)))
	// A custom function call carries no per-call price — the same rule the
	// request side applies to the "function" tool type.
	assert.Nil(t, ResponsesExecutedTools([]byte(`{"output":[{"type":"function_call","name":"f","arguments":"{}"}]}`)))
	assert.Nil(t, ResponsesExecutedTools(nil))
	assert.Nil(t, ResponsesExecutedTools([]byte(`{broken`)))
}
