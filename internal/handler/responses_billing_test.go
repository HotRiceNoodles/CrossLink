package handler

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 方案 L1/L2 acceptance: the billing extraction and settlement math over the
// real helper set — tier/requested from the request body, executed from the
// completed object, and the neutral-by-default pricing formula.

func TestBillingExtract_TierAndRequested(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-x","service_tier":"priority","tools":[
		{"type":"function","name":"f1"},
		{"type":"web_search"},
		{"type":"web_search"},
		{"type":"computer"}],"input":"hi"}`
	tier, requested := extractResponsesTierAndRequested([]byte(body))
	assert.Equal(t, "priority", tier)
	assert.Equal(t, []string{"web_search", "computer"}, requested,
		"function tools are client-side (not billing-relevant); duplicates deduped")
}

func TestBillingExtract_ExecutedFromOutput(t *testing.T) {
	t.Parallel()
	payload := `{"output":[
		{"type":"reasoning"},
		{"type":"message"},
		{"type":"web_search_call","id":"ws_1"},
		{"type":"computer_call","id":"cc_1"},
		{"type":"web_search_call","id":"ws_2"}]}`
	assert.Equal(t, []string{"web_search_call", "computer_call"}, extractExecutedToolTypes([]byte(payload)))
	assert.Nil(t, extractExecutedToolTypes(nil))
}

func TestBillingSettlement_NeutralAndConfigured(t *testing.T) {
	t.Parallel()
	b := &responsesBilling{ServiceTier: "priority", Executed: []string{"web_search_call"}}

	// Unconfigured: neutral — mult=1, no tool price → total == plain token cost.
	cost := computeResponsesSettlement(b, responsesBillingConfig{}, 1000, 500, 0.003, 0.006)
	assert.InDelta(t, (1000*0.003+500*0.006)/1000, cost.TotalCost, 1e-12)
	assert.InDelta(t, 1.0, cost.TierMult, 1e-12)

	// Configured: mult 1.5 + web_search_call 10.0.
	cfg := responsesBillingConfig{
		ServiceTierMultipliers: map[string]float64{"priority": 1.5},
		ToolPrices:             map[string]float64{"web_search_call": 10.0},
	}
	cost = computeResponsesSettlement(b, cfg, 1000, 500, 0.003, 0.006)
	token := (1000*0.003 + 500*0.006) / 1000
	assert.InDelta(t, token*1.5+10.0, cost.TotalCost, 1e-12)
	assert.InDelta(t, 10.0, cost.ToolCost, 1e-12)

	// Unknown tier → mult 1 (neutral).
	cost = computeResponsesSettlement(&responsesBilling{ServiceTier: "flex"}, cfg, 0, 0, 0, 0)
	assert.InDelta(t, 1.0, cost.TierMult, 1e-12)
}

// Prompt-cache pricing rides the same settlement as the tier and tool rules:
// neutral unless the mapping sets a multiplier, tier-scaled like the token
// cost, tools never discounted.
func TestBillingSettlement_PromptCachePricing(t *testing.T) {
	t.Parallel()
	b := &responsesBilling{ServiceTier: "priority", Executed: []string{"web_search_call"}}
	cfg := responsesBillingConfig{
		ServiceTierMultipliers: map[string]float64{"priority": 1.5},
		ToolPrices:             map[string]float64{"web_search_call": 10.0},
	}
	const in, out, read, write = 1000, 500, 400, 100
	const inPrice, outPrice = 0.003, 0.006
	token := (in*inPrice + out*outPrice) / 1000

	// Responses default: list price, discount exactly 0.
	cost, disc := computeResponsesSettlementPriced(b, cfg, in, out, read, write, inPrice, outPrice, service.DefaultCachePricing("responses"))
	assert.InDelta(t, token*1.5+10.0, cost.TotalCost, 1e-12)
	assert.Zero(t, disc)

	// read 0.5×, write 2× → −inPrice·read·0.5/1000 + inPrice·write·1/1000
	cost, disc = computeResponsesSettlementPriced(b, cfg, in, out, read, write, inPrice, outPrice,
		service.CachePricingOf(service.DefaultCachePricing("responses"), json.RawMessage(`{"cache_read_multiplier":0.5,"cache_write_multiplier":2}`)))
	adjusted := token - (inPrice*float64(read)*0.5-inPrice*float64(write)*1)/1000
	assert.InDelta(t, adjusted*1.5+10.0, cost.TotalCost, 1e-12)
	assert.InDelta(t, (token-adjusted)*1.5, disc, 1e-12, "discount is tier-scaled and excludes tools")
	assert.InDelta(t, adjusted, cost.TokenCost, 1e-12, "token_cost stays the cache-adjusted figure so token×tier+tools=total still holds")
}

func TestBillingContext_RequestThenOutputMerge(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}"))

	setResponsesBillingRequest(c, []byte(`{"service_tier":"auto","tools":[{"type":"file_search"}]}`))
	setResponsesBillingOutput(c, []byte(`{"output":[{"type":"file_search_call"}]}`))
	b := billingFromContext(c)
	assert.Equal(t, "auto", b.ServiceTier)
	assert.Equal(t, []string{"file_search"}, b.Requested)
	assert.Equal(t, []string{"file_search_call"}, b.Executed)
}

func TestBillingStream_CompletedCapturesExecuted(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"r9"}}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"r9","usage":{"input_tokens":10,"output_tokens":5},"output":[{"type":"web_search_call"}]}}`,
		"",
	}, "\n")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}"))
	// Same sequence as handleStream's passthrough branch: request facts first,
	// the tier once the passthrough route serves.
	body := []byte(`{"service_tier":"priority","tools":[{"type":"web_search"}]}`)
	setResponsesBillingTranslated(c, body)
	setResponsesBillingTier(c, body)

	require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"))
	assert.Equal(t, 10, c.GetInt("input_tokens"))
	assert.Equal(t, 5, c.GetInt("output_tokens"))
	b := billingFromContext(c)
	assert.Equal(t, "priority", b.ServiceTier, "a passthrough request records the tier it carried")
	assert.Equal(t, []string{"web_search_call"}, b.Executed, "stream terminal event feeds executed types")
	assert.Equal(t, sse, w.Body.String(), "byte passthrough intact")
}

// A translated (3B) dispatch never carried service_tier upstream, so it must
// record no tier — even when the request asked for one and the stream path
// had already recorded it from a passthrough attempt. Settlement then stays
// neutral whatever the mapping's tier multipliers say.
func TestBillingTranslated_DropsTierKeepsRequested(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	newCtx := func() *gin.Context {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}"))
		return c
	}
	body := []byte(`{"service_tier":"priority","tools":[{"type":"web_search"}]}`)
	cfg := responsesBillingConfig{ServiceTierMultipliers: map[string]float64{"priority": 1.5}}

	// Non-stream 3B: nothing was recorded before.
	c := newCtx()
	setResponsesBillingTranslated(c, body)
	b := billingFromContext(c)
	assert.Empty(t, b.ServiceTier)
	assert.Equal(t, []string{"web_search"}, b.Requested, "declared tools are still recorded")
	assert.InDelta(t, 1.0, computeResponsesSettlement(b, cfg, 10, 5, 0.003, 0.006).TierMult, 1e-12,
		"no multiplier for a tier the upstream never got")

	// Stream: a passthrough attempt recorded the tier, then the request is
	// served by a translation instead — the tier must be cleared.
	c = newCtx()
	setResponsesBillingTranslated(c, body)
	setResponsesBillingTier(c, body)
	assert.Equal(t, "priority", billingFromContext(c).ServiceTier, "a serving passthrough records the tier")
	setResponsesBillingTranslated(c, body)
	b = billingFromContext(c)
	assert.Empty(t, b.ServiceTier)
	assert.Equal(t, []string{"web_search"}, b.Requested)

	// A passthrough request without a tier stays tierless.
	c = newCtx()
	setResponsesBillingTranslated(c, []byte(`{"input":"hi"}`))
	setResponsesBillingTier(c, []byte(`{"input":"hi"}`))
	assert.Empty(t, billingFromContext(c).ServiceTier)
}
