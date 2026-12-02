package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Anthropic prices prompt-cache writes by TTL: 5-minute writes at 1.25× the
// base input price, 1-hour writes at 2×. The 1-hour count is a subset of the
// cache-write count, which is itself a subset of the input count.

func TestCachePricing_OneHourWritesTakeTheirOwnPremium(t *testing.T) {
	t.Parallel()

	// 1000 input (400 cache reads, 300 cache writes of which 100 are 1h), 100 output.
	// full        = 0.01*1000/1000 + 0.03*100/1000          = 0.013
	// reads       = -0.01*400*0.9/1000                     = -0.0036
	// 5m writes   = +0.01*200*0.25/1000                    = +0.0005
	// 1h writes   = +0.01*100*1.0/1000                     = +0.001
	cc := AnthropicCachePricing.CostWithTTL(1000, 100, 400, 300, 100, 0.01, 0.03)
	assert.InDelta(t, 0.013, cc.Full, 1e-12, "full is the plain token cost: every token once")
	assert.InDelta(t, 0.0109, cc.Cost, 1e-12)
	assert.InDelta(t, 0.0021, cc.Discount, 1e-12)

	// Without a TTL split every write takes the 5-minute premium, and Cost is
	// exactly CostWithTTL with no 1-hour share.
	flat := AnthropicCachePricing.Cost(1000, 100, 400, 300, 0.01, 0.03)
	assert.InDelta(t, 0.013-0.0036+0.01*300*0.25/1000, flat.Cost, 1e-12)
	assert.InDelta(t, flat.Cost, AnthropicCachePricing.CostWithTTL(1000, 100, 400, 300, 0, 0.01, 0.03).Cost, 1e-12)
	assert.Greater(t, cc.Cost, flat.Cost, "1-hour writes are the more expensive write")
}

func TestCachePricing_ZeroValueStaysNoOpAndNeverAddsTokens(t *testing.T) {
	t.Parallel()

	var zero CachePricing
	cc := zero.CostWithTTL(1000, 100, 400, 300, 100, 0.01, 0.03)
	assert.InDelta(t, cc.Full, cc.Cost, 1e-12, "the zero-value pricing adjusts nothing, 1-hour writes included")
	assert.Zero(t, cc.Discount)

	// A pricing without a separate 1-hour premium bills those writes like the others.
	noSplit := CachePricing{ReadDiscount: 0.9, WritePremium: 0.25}
	assert.InDelta(t, noSplit.Cost(1000, 0, 0, 300, 0.01, 0.03).Cost,
		noSplit.CostWithTTL(1000, 0, 0, 300, 100, 0.01, 0.03).Cost, 1e-12)

	// The 1-hour share is clamped into the writes: it can never add tokens
	// (1000 input only, so list price is exactly 0.01 whatever the share says).
	for _, share := range []int{5000, -5} {
		clamped := zero.CostWithTTL(1000, 0, 0, 300, share, 0.01, 0.03)
		assert.InDelta(t, 0.01, clamped.Full, 1e-12)
		assert.InDelta(t, clamped.Full, clamped.Cost, 1e-12)
	}
	all1h := AnthropicCachePricing.CostWithTTL(1000, 0, 0, 300, 300, 0.01, 0.03).Cost
	all5m := AnthropicCachePricing.Cost(1000, 0, 0, 300, 0.01, 0.03).Cost
	assert.InDelta(t, all5m+0.01*300*0.75/1000, all1h, 1e-12,
		"300 writes at 1h cost 0.75x input price more than 300 writes at 5m")
}

// An operator's cache_write_multiplier is one flat write price: it applies to
// writes of either TTL and drops the route default's 1-hour premium.
func TestCachePricingOf_FlatWriteMultiplierAppliesToBothTTLs(t *testing.T) {
	t.Parallel()

	p := CachePricingOf(AnthropicCachePricing, json.RawMessage(`{"cache_write_multiplier":1.5}`))
	assert.InDelta(t, 0.5, p.WritePremium, 1e-12)
	assert.Zero(t, p.WritePremium1h)
	cc := p.CostWithTTL(1000, 0, 0, 300, 100, 0.01, 0.03)
	assert.InDelta(t, 0.01+0.01*300*0.5/1000, cc.Cost, 1e-12)

	// Unset, the route default keeps its TTL split.
	assert.InDelta(t, 1.0, CachePricingOf(AnthropicCachePricing, json.RawMessage(`{"cache_read_multiplier":0.5}`)).WritePremium1h, 1e-12)
}

func TestCachePricingOf_ExplicitWrite1hMultiplier(t *testing.T) {
	t.Parallel()

	// All three multipliers on a neutral route (e.g. /v1/chat/completions or /v1/responses).
	p := CachePricingOf(CachePricing{}, json.RawMessage(`{"cache_read_multiplier":0.1,"cache_write_multiplier":1.25,"cache_write_1h_multiplier":2.0}`))
	assert.InDelta(t, 0.9, p.ReadDiscount, 1e-12)
	assert.InDelta(t, 0.25, p.WritePremium, 1e-12)
	assert.InDelta(t, 1.0, p.WritePremium1h, 1e-12)
	cc := p.CostWithTTL(1000, 100, 400, 300, 100, 0.01, 0.03)
	assert.InDelta(t, 0.0109, cc.Cost, 1e-12)
	assert.InDelta(t, 0.0021, cc.Discount, 1e-12)

	// Setting only cache_write_1h_multiplier preserves the route default's 5m premium.
	p2 := CachePricingOf(AnthropicCachePricing, json.RawMessage(`{"cache_write_1h_multiplier":2.5}`))
	assert.InDelta(t, 0.25, p2.WritePremium, 1e-12)
	assert.InDelta(t, 1.5, p2.WritePremium1h, 1e-12)

	// Explicitly setting cache_write_1h_multiplier=1.0 pins 1h writes to 1x
	// (0 premium) instead of falling back to the 5m WritePremium (1.25x).
	p3 := CachePricingOf(AnthropicCachePricing, json.RawMessage(`{"cache_write_1h_multiplier":1.0}`))
	assert.InDelta(t, 0.25, p3.WritePremium, 1e-12)
	assert.Zero(t, p3.WritePremium1h)
	assert.True(t, p3.WritePremium1hSet)
	// full=0.013, read=-0.0036, 5m(200)=+0.0005, 1h(100)=+0 => 0.0099
	cc3 := p3.CostWithTTL(1000, 100, 400, 300, 100, 0.01, 0.03)
	assert.InDelta(t, 0.0099, cc3.Cost, 1e-12)
}

func TestResponsesSettlementWithTTL_Applies1hPremiumAndTier(t *testing.T) {
	t.Parallel()

	billing := &ResponsesBilling{ServiceTier: "priority", Executed: []string{"web_search_call"}}
	pricing := ResponsesPricing{
		ServiceTierMultipliers: map[string]float64{"priority": 2.0},
		ToolPrices:             map[string]float64{"web_search_call": 0.05},
	}
	cost, discount := ResponsesSettlementWithTTL(billing, pricing, 1000, 100, 400, 300, 100, 0.01, 0.03, AnthropicCachePricing)
	assert.InDelta(t, 0.0109, cost.TokenCost, 1e-12)
	assert.InDelta(t, 2.0, cost.TierMult, 1e-12)
	assert.InDelta(t, 0.05, cost.ToolCost, 1e-12)
	assert.InDelta(t, 0.0109*2+0.05, cost.TotalCost, 1e-12)
	assert.InDelta(t, 0.0021*2, discount, 1e-12)
}
