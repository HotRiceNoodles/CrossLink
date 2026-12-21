package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// G-R3 (coverage matrix): /v1/responses must take the M5 ceiling reservation
// against the final execution chain — a request whose budget cannot cover the
// most expensive candidate is refused up front (429 budget_exceeded), and the
// upstream is never called.

func TestResponses_GRCeilingBudgetReserve(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newBudgetSvc := func(t *testing.T) *service.BudgetService {
		t.Helper()
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		return service.NewBudgetService(rdb)
	}

	// The M5 ceiling estimate maximizes (in·inPrice + maxOut·outPrice)/1000
	// over candidates — the stub mapping must carry non-zero prices or the
	// reservation skips (estimate 0 = unmetered semantics).
	pricedResolver := func(t *testing.T, prov provider.Provider) *routerpkg.Resolver {
		t.Helper()
		reg := provider.NewRegistry()
		reg.Register("fake-image", prov)
		repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{
			"test-model": {{
				ID: 1, ProviderModel: "img-1", Weight: 1, Status: 1,
				InputPrice: 1.0, OutputPrice: 1.0, // single-currency design: no per-model currency
				Provider: model.Provider{ID: 1, Name: "fake-image", Status: 1},
			}},
		}}
		return routerpkg.NewResolver(reg, repo, provider.NewHealthTracker(),
			map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
			nil, nil, nil, nil)
	}

	t.Run("budget would be exceeded → 429 before any upstream call", func(t *testing.T) {
		svc, _ := newUsageSvc(t)
		p := &responses3BCapturingProvider{}
		h := NewResponsesHandler(pricedResolver(t, p), svc, nil, nil, nil, nil, nil)
		h.SetBudgetSvc(newBudgetSvc(t))

		r := gin.New()
		r.POST("/v1/responses", func(c *gin.Context) {
			// The BudgetCheck middleware stashes the scopes in production; the
			// reservation core reads exactly this key.
			c.Set("budget_scopes", []service.BudgetScope{{Scope: "key", ID: "gr3", Period: "monthly", Limit: 1}})
			c.Next()
		}, h.HandleResponses)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"a long enough prompt to estimate","max_output_tokens":4000}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusTooManyRequests, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "budget_exceeded")
		assert.Nil(t, p.got, "G-R3: upstream must not be called when the ceiling is uncovered")
	})

	t.Run("no configured scopes → request proceeds", func(t *testing.T) {
		svc, _ := newUsageSvc(t)
		p := &responses3BCapturingProvider{}
		h := NewResponsesHandler(newImageTestResolverFor(t, ``, p), svc, nil, nil, nil, nil, nil)
		h.SetBudgetSvc(newBudgetSvc(t)) // wired but no budget_scopes in context

		r := gin.New()
		r.POST("/v1/responses", h.HandleResponses)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.NotNil(t, p.got, "no scopes ⇒ reservation is a no-op and dispatch proceeds")
	})
}
