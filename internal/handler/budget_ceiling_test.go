package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M5: the ceiling reservation — estimate covers the most expensive candidate
// of the expanded chain, so a cheap-primary → pricey-fallback failover cannot
// spend past what was reserved.

func TestBudgetCeilingEstimate(t *testing.T) {
	t.Parallel()
	cheap := &router.RouteResult{InputPrice: 0.001, OutputPrice: 0.002}
	pricey := &router.RouteResult{InputPrice: 0.01, OutputPrice: 0.02}
	unmetered := &router.RouteResult{}

	// The ceiling must be the pricey candidate's estimate, not the primary's.
	ceiling := budgetCeilingEstimate(1000, 500, []*router.RouteResult{cheap, pricey, nil})
	want := (float64(1000)*0.01 + float64(500)*0.02) / 1000
	assert.Equal(t, want, ceiling)

	// All candidates unmetered → zero → legacy skip-reservation behavior.
	assert.Zero(t, budgetCeilingEstimate(1000, 500, []*router.RouteResult{unmetered}))
	assert.Zero(t, budgetCeilingEstimate(1000, 500, nil))
}

func TestReserveBudgetCeilingSkipPaths(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	routes := []*router.RouteResult{{InputPrice: 0.01, OutputPrice: 0.02}}

	// No budget service (feature off) → proceed.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	assert.True(t, reserveBudgetCeilingForRequest(c, nil, nil, 100, 500, routes, 0))

	// No routes → proceed (caller guards len(routes) > 0; belt-and-braces).
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	assert.True(t, reserveBudgetCeilingForRequest(c2, nil, nil, 100, 500, nil, 0))
}

func TestReserveBudgetCeiling_AppliesKeyPriceMultiplier(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	budgetSvc := service.NewBudgetService(rdb)

	// Upstream ceiling = (1000*0.01 + 500*0.02)/1000 = 0.02.
	// With key.PriceMultiplier = 1.5, billable reservation = 0.03.
	// Limit = 0.025: 1× (0.02) would pass, but 1.5× (0.03) must exceed budget.
	routes := []*router.RouteResult{{InputPrice: 0.01, OutputPrice: 0.02}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("request_id", "req-mult-reject")
	c.Set("api_key", &model.APIKey{ID: 1, PriceMultiplier: 1.5, MaxBudget: 0.025, BudgetPeriod: "monthly"})
	c.Set("budget_scopes", []service.BudgetScope{{Scope: "key", ID: "1", Period: "monthly", Limit: 0.025}})

	assert.False(t, reserveBudgetCeilingExpanded(c, budgetSvc, 1000, 500, routes), "billable estimate 0.03 must reject against 0.025 limit")
	assert.Equal(t, http.StatusTooManyRequests, w.Code)

	// With limit = 0.05, reservation lands at 0.03 (not upstream 0.02).
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c2.Set("request_id", "req-mult-allow")
	c2.Set("api_key", &model.APIKey{ID: 2, PriceMultiplier: 1.5, MaxBudget: 0.05, BudgetPeriod: "monthly"})
	c2.Set("budget_scopes", []service.BudgetScope{{Scope: "key", ID: "2", Period: "monthly", Limit: 0.05}})

	require.True(t, reserveBudgetCeilingExpanded(c2, budgetSvc, 1000, 500, routes))
	resVal, ok := c2.Get("budget_reservations")
	require.True(t, ok)
	res := resVal.(*service.BudgetReservations)
	assert.InDelta(t, 0.03, res.Reserved["key"], 1e-9)
}
