package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// ReportBudgetUsage runs AFTER the handler and charges c.Get("cost") when the
// handler set it, otherwise tokens x list price. The Responses handler used to
// leave it unset, so a mapping with a tier multiplier, tool prices or a cache
// multiplier charged the budget LESS than the ledger row it had just written.

const pricedResponsesExtra = `{"supports_responses":true,` +
	`"service_tier_multipliers":{"priority":1.5},"tool_prices":{"web_search_call":10},"cache_read_multiplier":0.5}`

// newPricedResponsesResolver is newImageTestResolverFor with list prices on the
// mapping (0.003 in / 0.006 out per 1K): priced and list cost differ only when the
// mapping's billing rules say so.
func newPricedResponsesResolver(t *testing.T, extraCfg string, prov provider.Provider) *routerpkg.Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("fake-priced", prov)
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{
		"test-model": {{
			ID: 1, ProviderModel: "m-1", Weight: 1, Status: 1,
			InputPrice: 0.003, OutputPrice: 0.006,
			ExtraConfig: datatypes.JSON(extraCfg),
			Provider:    model.Provider{ID: 1, Name: "fake-priced", Status: 1},
		}},
	}}
	return routerpkg.NewResolver(reg, repo, provider.NewHealthTracker(),
		map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
		nil, nil, nil, nil)
}

// doResponsesRequestCapturingCost serves the request behind a middleware that
// reads "cost" exactly where the budget middleware would, and returns it.
func doResponsesRequestCapturingCost(t *testing.T, h *ResponsesHandler, body string) (*httptest.ResponseRecorder, float64, bool) {
	t.Helper()
	var budgetCost float64
	var costSeen bool
	capture := func(c *gin.Context) {
		c.Next()
		v, ok := c.Get("cost")
		costSeen = ok
		budgetCost, _ = v.(float64)
	}
	r := gin.New()
	r.POST("/v1/responses", capture, h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w, budgetCost, costSeen
}

// Fixture: 1000 in / 500 out at 0.003 / 0.006 per 1K = 0.006 list; 400 of the input
// read from the prompt cache at 0.5x = -0.0006; the priority tier at 1.5x.
const (
	pricedResponsesListCost   = 0.006
	pricedResponsesTokenCost  = 0.0054
	pricedResponsesTotalCost  = pricedResponsesTokenCost * 1.5
	pricedResponsesCacheDisc  = (pricedResponsesListCost - pricedResponsesTokenCost) * 1.5
	pricedResponsesTieredBody = `{"model":"test-model","input":"hi","service_tier":"priority"}`
)

func TestResponses_BudgetMiddlewareSeesPricedCost_RawPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	raw := []byte(`{"id":"resp_1","object":"response","service_tier":"priority","usage":{"input_tokens":1000,"output_tokens":500,"input_tokens_details":{"cached_tokens":400}}}`)
	h := NewResponsesHandler(newPricedResponsesResolver(t, pricedResponsesExtra, &fakeResponses3AProvider{raw: raw}),
		svc, nil, nil, nil, nil, nil)

	w, budgetCost, costSeen := doResponsesRequestCapturingCost(t, h, pricedResponsesTieredBody)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	require.True(t, costSeen, `the handler must publish "cost" for ReportBudgetUsage`)
	assert.InDelta(t, pricedResponsesTotalCost, budgetCost, 1e-12, "budget is charged the priced cost")
	assert.Greater(t, absCostDiff(budgetCost, pricedResponsesListCost), 1e-9, "not the tokens x list price the middleware falls back to")
	assert.Greater(t, absCostDiff(budgetCost, pricedResponsesListCost*1.5), 1e-9, "and not the tier price without the cache discount")

	rows := waitForUsageRows(t, db, 1)
	assert.InDelta(t, budgetCost, rows[0].Cost, 1e-12, "ledger row and budget charge are the same number")
	require.NotNil(t, rows[0].CacheDiscount)
	assert.InDelta(t, pricedResponsesCacheDisc, *rows[0].CacheDiscount, 1e-12)
}

// The translated path (upstream without native Responses) bills the requested tier
// at 1x, so here the priced cost is the cache-adjusted token cost alone.
func TestResponses_BudgetMiddlewareSeesPricedCost_Translated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	p := &responses3BCapturingProvider{}
	p.chatOverride = func() *domain.OpenAIResponse {
		return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
			Usage: domain.OpenAIUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500,
				PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 400}}}
	}
	h := NewResponsesHandler(newPricedResponsesResolver(t, `{"service_tier_multipliers":{"priority":1.5},"cache_read_multiplier":0.5}`, p),
		svc, nil, nil, nil, nil, nil)

	w, budgetCost, costSeen := doResponsesRequestCapturingCost(t, h, pricedResponsesTieredBody)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	require.True(t, costSeen)
	assert.InDelta(t, pricedResponsesTokenCost, budgetCost, 1e-12)
	assert.Greater(t, absCostDiff(budgetCost, pricedResponsesListCost), 1e-9, "the cache discount must reach the budget charge")
	rows := waitForUsageRows(t, db, 1)
	assert.InDelta(t, budgetCost, rows[0].Cost, 1e-12)
}

func absCostDiff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// Without billing rules the priced cost IS tokens x list price: publishing it
// changes nothing for an unconfigured mapping.
func TestResponses_BudgetMiddlewareSeesPricedCost_NeutralEqualsList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _ := newUsageSvc(t)
	raw := []byte(`{"id":"resp_1","object":"response","usage":{"input_tokens":1000,"output_tokens":500}}`)
	h := NewResponsesHandler(newPricedResponsesResolver(t, `{"supports_responses":true}`, &fakeResponses3AProvider{raw: raw}),
		svc, nil, nil, nil, nil, nil)

	w, budgetCost, costSeen := doResponsesRequestCapturingCost(t, h, `{"model":"test-model","input":"hi"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	assert.True(t, costSeen)
	assert.InDelta(t, pricedResponsesListCost, budgetCost, 1e-12)
}
