package handler

// A response-cache HIT is billed on the prompt cache of the request that filled the entry: its
// cache reads and writes at the pricing that request gave them, on the row and in its lines.
// Found by measuring every lane in a real process (2026-12-30): the HIT billed every cached
// input token at the plain price, where the filling request had paid less for them.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A HIT of an answer whose request read part of its input from the prompt cache is billed as that
// request was: the reads at the mapping's read price, on the row and in its lines. It used to bill
// every cached input token at the plain price — the list price, where the request that filled the
// entry had paid less — and to say nothing of the cache reads.
func TestCacheHit_BillsThePromptCacheReadsAsTheFilledRequestDid(t *testing.T) {
	t.Parallel()
	db := chatLinesDB(t)
	mr := miniredis.RunT(t)
	cacheSvc := service.NewCacheService(redis.NewClient(&redis.Options{Addr: mr.Addr()}), db,
		config.CacheConfig{Enabled: true, DefaultTTL: time.Minute, MaxBodySize: 1 << 20})
	cp, _ := crypto.NewProvider("standard")
	p := &linesChatUpstream{usage: cachePricingUsage()}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	seq := 0
	r.Use(func(c *gin.Context) {
		seq++
		c.Set("request_id", fmt.Sprintf("req-cache-reads-hit-%d", seq))
		c.Next()
	})
	r.Use(middleware.Cache(cacheSvc, cp, nil, NewCacheHitBiller(h.usageSvc), nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		var req domain.OpenAIRequest
		require.NoError(t, json.NewDecoder(c.Request.Body).Decode(&req))
		h.handleNonStream(c, cachePricingRoutes(p, `{"cache_read_multiplier":0.1}`), &req, nil, 0, time.Now(), "")
	})
	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"synthetic","messages":[{"role":"user","content":"hi"}]}`)))
		return w
	}

	first := post()
	require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())
	require.Equal(t, "MISS", first.Header().Get("X-Cache"))
	second := post()
	require.Equal(t, http.StatusOK, second.Code, "body=%s", second.Body.String())
	require.Equal(t, "HIT", second.Header().Get("X-Cache"), "the second identical request is served from the cache")

	rows := waitForUsageRows(t, db, 2)
	filled, hit := rows[0], rows[1]
	require.False(t, filled.CacheHit)
	require.True(t, hit.CacheHit)

	// 100 input (40 of them cache reads, 10 cache writes) at 2 / 1K with the reads at a tenth,
	// 50 output at 8 / 1K.
	want := (service.CachePricing{ReadDiscount: 0.9}).CostWithTTL(cachePricingInTok, cachePricingOutTok,
		cachePricingRead, cachePricingWrite, 0, cachePricingInPrice, cachePricingOutPrice).Cost
	require.Less(t, want, cachePricingListCost)
	require.InDelta(t, want, filled.Cost, 1e-12, "the request that filled the entry")
	assert.Equal(t, cachePricingRead, hit.CacheReadTokens, "the HIT's row carries the cache reads")
	assert.Equal(t, cachePricingWrite, hit.CacheCreationTokens)
	assert.InDelta(t, want, hit.Cost, 1e-12, "the HIT costs what the request that filled the entry cost")

	lines := linesOfUsageRow(t, db, hit.RequestID)
	read := lineByMeterOf(t, lines, model.BillingMeterCacheRead)
	assert.Equal(t, float64(cachePricingRead), read.Quantity)
	assert.InDelta(t, cachePricingRead*cachePricingInPrice*0.1/1000, read.SupplierAmount, 1e-12, "billed at the mapping's read price")
	assert.Contains(t, string(read.Attrs), `"cache_hit":true`)
	assertLinesAddUpTo(t, &hit, lines)
}

// The /v1/messages lane, the same, with the whole prompt cache on the answer: reads, 5-minute
// writes and 1-hour writes. A HIT of it is billed as the request that filled the entry was, and
// its lines split the meters the way that request's lines did.
func TestCacheHit_MessagesBillsThePromptCacheAsTheFilledRequestDid(t *testing.T) {
	t.Parallel()
	db := chatLinesDB(t)
	mr := miniredis.RunT(t)
	usageSvc := service.NewUsageService(repository.NewUsageLogRepo(db))
	cacheSvc := service.NewCacheService(redis.NewClient(&redis.Options{Addr: mr.Addr()}), db,
		config.CacheConfig{Enabled: true, DefaultTTL: time.Minute, MaxBodySize: 1 << 20})
	cp, _ := crypto.NewProvider("standard")
	reg := provider.NewRegistry()
	reg.Register("fake", &ttlSplitProvider{fakeNonStreamProvider{name: "retest"}})
	resolver := router.NewResolver(reg, &ttlPricedModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := &AnthropicHandler{
		svc:      service.NewGatewayService(resolver, nil, nil, nil, nil),
		resolver: resolver,
		usageSvc: usageSvc,
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	seq := 0
	r.Use(func(c *gin.Context) {
		seq++
		c.Set("api_key", &model.APIKey{ID: 42})
		c.Set("request_id", fmt.Sprintf("req-messages-prompt-cache-hit-%d", seq))
		c.Next()
	})
	r.Use(middleware.Cache(cacheSvc, cp, nil, NewCacheHitBiller(usageSvc), nil))
	r.POST("/v1/messages", h.HandleMessages)
	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"test-model","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)))
		return w
	}

	first := post()
	require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())
	require.Equal(t, "MISS", first.Header().Get("X-Cache"))
	second := post()
	require.Equal(t, http.StatusOK, second.Code, "body=%s", second.Body.String())
	require.Equal(t, "HIT", second.Header().Get("X-Cache"))

	rows := waitForUsageRows(t, db, 2)
	filled, hit := rows[0], rows[1]
	require.False(t, filled.CacheHit)
	require.True(t, hit.CacheHit)
	// 1000 input (300 plain, 400 reads, 200 writes, 100 of them at the 1-hour TTL) and 100
	// output, at 0.01 / 0.03: the route's default prompt-cache pricing.
	const want = 0.013 - 0.0036 + 0.0005 + 0.001
	require.InDelta(t, want, filled.Cost, 1e-12, "the request that filled the entry")
	assert.Equal(t, 400, hit.CacheReadTokens, "the HIT's row carries the cache reads")
	assert.Equal(t, 300, hit.CacheCreationTokens, "every write, the 1-hour ones included")
	assert.Equal(t, 100, hit.CacheCreation1hTokens)
	assert.InDelta(t, want, hit.Cost, 1e-12, "the HIT costs what the request that filled the entry cost")

	lines := linesOfUsageRow(t, db, hit.RequestID)
	for meter, priced := range map[string]struct {
		quantity, amount float64
	}{
		model.BillingMeterInput:        {300, 0.003},
		model.BillingMeterCacheRead:    {400, 0.0004},
		model.BillingMeterCacheWrite:   {200, 0.0025},
		model.BillingMeterCacheWrite1h: {100, 0.002},
		model.BillingMeterOutput:       {100, 0.003},
	} {
		l := lineByMeterOf(t, lines, meter)
		assert.Equal(t, priced.quantity, l.Quantity, meter)
		assert.InDelta(t, priced.amount, l.SupplierAmount, 1e-12, meter)
	}
	require.Len(t, lines, 5)
	assertLinesAddUpTo(t, &hit, lines)
}
