package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tierFp(v float64) *float64 { return &v }

// tieredRoute is a route as the resolver left it for an ESTIMATED prompt of
// 50 tokens: on the short tier (both prices halved). The tier boundary sits
// at 100 input tokens.
func tieredRoute(t *testing.T, p provider.Provider) *router.RouteResult {
	t.Helper()
	short := pricing.Rule{ID: 1, Kind: pricing.KindContextTier, Min: 0, Max: 100, MultIn: tierFp(0.5), MultOut: tierFp(0.5)}
	long := pricing.Rule{ID: 2, Kind: pricing.KindContextTier, Min: 100, Max: -1, AbsIn: tierFp(4), AbsOut: tierFp(8)}
	route := &router.RouteResult{
		Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{},
		InputPrice: 2, OutputPrice: 8, ModelID: 42,
		Pricing: pricing.NewRoutePrice(2, 8, []pricing.Rule{short, long}, time.Now(), 0),
	}
	route.Reprice(50)
	require.Equal(t, 1.0, route.InputPrice, "routing time priced the short tier")
	return route
}

// A pricing rule's context tier is chosen at routing on the request's
// estimated prompt size and re-run at settlement with the tokens the upstream
// reported. Upstream usage here is 100 input / 50 output tokens
// (cachePricingUsage) — the long tier.
func TestOpenAISettlement_RerunsContextTierWithActualTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name   string
		stream bool
	}{{"non-stream", false}, {"stream", true}} {
		t.Run(tc.name, func(t *testing.T) {
			db := cachePricingDB(t)
			p := provider.Provider(&cachePricingNonStreamProvider{})
			if tc.stream {
				p = &cachePricingStreamProvider{}
			}
			route := tieredRoute(t, p)
			h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req := &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
			if tc.stream {
				c.Request.Header.Set("Accept", "text/event-stream")
				req.Stream = true
				h.handleStream(c, []*router.RouteResult{route}, req, nil, 0, time.Now(), "")
			} else {
				h.handleNonStream(c, []*router.RouteResult{route}, req, nil, 0, time.Now(), "")
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			// 100 actual input tokens is the long tier: 4 / 8 per 1K.
			// cost = 4×100/1000 + 8×50/1000 = 0.8
			assert.Equal(t, 4.0, c.GetFloat64("input_price"), "the budget settle reads the tier price")
			assert.Equal(t, 8.0, c.GetFloat64("output_price"))
			assert.InDelta(t, 0.8, c.GetFloat64("cost"), 1e-9)

			var rows []model.UsageLog
			require.Eventually(t, func() bool {
				db.Order("id").Find(&rows)
				return len(rows) >= 1
			}, 2*time.Second, 10*time.Millisecond, "usage row must be written")
			require.Len(t, rows, 1)
			assert.InDelta(t, 0.8, rows[0].Cost, 1e-9, "billed cost")
			var detail pricing.Detail
			require.NoError(t, json.Unmarshal(rows[0].PricingDetail, &detail), "pricing_detail=%s", rows[0].PricingDetail)
			assert.Equal(t, 2.0, detail.ListInputPrice)
			assert.Equal(t, 4.0, detail.InputPrice)
			assert.Equal(t, 8.0, detail.OutputPrice)
			require.Len(t, detail.Hits, 1)
			assert.Equal(t, int64(2), detail.Hits[0].RuleID)
			assert.Equal(t, cachePricingInTok, detail.Hits[0].InputTokens)
		})
	}
}

// Without rules the row carries no pricing record: nothing to explain.
func TestOpenAISettlement_ListPriceHasNoPricingDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := cachePricingDB(t)
	p := &cachePricingNonStreamProvider{}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, cachePricingRoutes(p, ""), &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")
	require.Equal(t, http.StatusOK, w.Code)
	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Empty(t, rows[0].PricingDetail)
}
