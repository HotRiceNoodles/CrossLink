package handler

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
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The billing lines of the rows the protocol handlers write, end to end: the
// handler attaches what the split needs (PricingInputs), the usage service
// derives the lines when it writes the row, and the lines add up to the row.
// The fixtures are those of the prompt-cache pricing tests. On the OpenAI lane
// upstream usage is 100 input tokens (40 of them cache reads, 10 cache writes)
// and 50 output tokens at ¥2 / ¥8 a thousand; on the Anthropic lane 1000 input
// (400 reads, 300 writes, 100 of them 1-hour) and 100 output at ¥0.01 / ¥0.03.

// chatLinesDB is an in-memory database with the usage table and the
// billing-lines table: a row written through it takes its lines with it, as a
// deployed gateway's does.
func chatLinesDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	// The usage row is written by a background goroutine; a single connection
	// keeps the private :memory: db shared with the test's reads.
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.UsageBillingLine{}))
	return db
}

func TestOpenAIChat_BillingLinesFollowTheRow(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	for _, tc := range cachePricingCases {
		for _, stream := range []bool{false, true} {
			name := tc.name
			if stream {
				name += "/stream"
			}
			t.Run(name, func(t *testing.T) {
				db := chatLinesDB(t)
				p := provider.Provider(&cachePricingNonStreamProvider{})
				if stream {
					p = &cachePricingStreamProvider{}
				}
				h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				c.Set("request_id", "req-chat")
				req := &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
				if stream {
					req.Stream = true
					c.Request.Header.Set("Accept", "text/event-stream")
					h.handleStream(c, cachePricingRoutes(p, tc.extra), req, nil, 0, time.Now(), "")
				} else {
					h.handleNonStream(c, cachePricingRoutes(p, tc.extra), req, nil, 0, time.Now(), "")
				}
				require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

				rows := waitForUsageRows(t, db, 1)
				lines := linesOfUsageRow(t, db, "req-chat")
				require.Len(t, lines, 4, "input, cache read, cache write, output")
				assert.Equal(t, []string{model.BillingMeterInput, model.BillingMeterCacheRead, model.BillingMeterCacheWrite, model.BillingMeterOutput},
					[]string{lines[0].Meter, lines[1].Meter, lines[2].Meter, lines[3].Meter})
				assert.Equal(t, float64(cachePricingInTok-cachePricingRead-cachePricingWrite), lines[0].Quantity)
				assert.Equal(t, float64(cachePricingRead), lines[1].Quantity)
				assert.Equal(t, float64(cachePricingWrite), lines[2].Quantity)
				assert.Equal(t, float64(cachePricingOutTok), lines[3].Quantity)
				assert.Equal(t, "req-chat", rows[0].RequestID)
				assert.Equal(t, rows[0].EventID, &lines[0].EventID, "the lines hang on the row's event")
				assertLinesAddUpTo(t, &rows[0], lines)
			})
		}
	}
}

// TestMessages_BillingLinesFollowTheRow: the Anthropic-inbound lane prices the
// cache at Anthropic's list (reads at a tenth, 5-minute writes at 1.25, the
// 1-hour share at 2), and the lines say so — five lines, the 1-hour writes of
// their own.
func TestMessages_BillingLinesFollowTheRow(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	// 0.013 (list) - 0.0036 (reads) + 0.0005 (200 writes at 1.25x) + 0.001 (100 writes at 2x)
	const wantCost = 0.0109
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			db := chatLinesDB(t)
			reg := provider.NewRegistry()
			reg.Register("fake", &ttlSplitProvider{fakeNonStreamProvider{name: "retest"}})
			resolver := router.NewResolver(reg, &ttlPricedModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
				router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
			}, nil, nil, nil, nil)
			h := &AnthropicHandler{
				svc:      service.NewGatewayService(resolver, nil, nil, nil, nil),
				resolver: resolver,
				usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)),
			}

			body := `{"model":"test-model","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("api_key", &model.APIKey{ID: 42})
			c.Set("request_id", "req-messages")
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			h.HandleMessages(c)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			rows := waitForUsageRows(t, db, 1)
			lines := linesOfUsageRow(t, db, "req-messages")
			require.Len(t, rows, 1)
			assert.InDelta(t, wantCost, rows[0].Cost, 1e-12)
			want := map[string]struct {
				quantity float64
				price    float64
			}{
				model.BillingMeterInput:        {300, 0.01},
				model.BillingMeterCacheRead:    {400, 0.001},
				model.BillingMeterCacheWrite:   {200, 0.0125},
				model.BillingMeterCacheWrite1h: {100, 0.02},
				model.BillingMeterOutput:       {100, 0.03},
			}
			require.Len(t, lines, len(want))
			for _, l := range lines {
				w := want[l.Meter]
				assert.Equal(t, w.quantity, l.Quantity, l.Meter)
				assert.InDelta(t, w.price, l.SupplierUnitPrice, 1e-12, l.Meter)
				delete(want, l.Meter)
			}
			assert.Empty(t, want, "every meter has its line")
			assertLinesAddUpTo(t, &rows[0], lines)
		})
	}
}

// A response-cache HIT bills the cached token counts at the price snapshot
// times the mapping's HIT multiplier, and the multiplier is not on the entry:
// its lines are the input and the output at prices scaled to the HIT's cost,
// with cache_hit in their attrs, and they add up to the row. A line's list
// price is the mapping's where the entry says it — a snapshot a pricing rule
// priced is not the list price — and the snapshot's own where the entry does
// not: a route no rule priced, or an entry a build before the list prices
// were kept stored.
func TestCacheHit_BillingLinesFollowTheRow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		cached service.CacheEntry
		list   [2]float64 // what the input and the output line name as the list price
	}{
		{"at list, or stored before the list prices were kept", service.CacheEntry{Model: "mock-hit", InputTokens: 12, OutputTokens: 6, InputPrice: 3, OutputPrice: 12}, [2]float64{3, 12}},
		{"a snapshot a pricing rule priced", service.CacheEntry{Model: "mock-hit", InputTokens: 12, OutputTokens: 6, InputPrice: 3, OutputPrice: 12, ListInputPrice: 2, ListOutputPrice: 8}, [2]float64{2, 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := chatLinesDB(t)
			bill := NewCacheHitBiller(service.NewUsageService(repository.NewUsageLogRepo(db)))

			cached := &tc.cached
			// Priced by the middleware: the entry's price snapshot (0.108) × the
			// mapping's HIT multiplier 0.5 → 0.054.
			cost := cached.HitCost(0.5)
			const requestID = "00000000-0000-0000-0000-000000077777"
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Set("request_id", requestID)
			c.Set("api_key", &model.APIKey{ID: 990655, PriceMultiplier: 1.3})
			c.Set("org_id", int64(990653))
			c.Set("cache_hit_latency_ms", int64(2))
			bill(c, cached, cost)

			// The row is written off the request: wait for it.
			var row model.UsageLog
			for i := 0; i < 100; i++ {
				if err := db.Where("request_id = ?", requestID).First(&row).Error; err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			lines := linesOfUsageRow(t, db, requestID)
			require.Len(t, lines, 2)
			assert.Equal(t, model.BillingMeterInput, lines[0].Meter)
			assert.Equal(t, float64(12), lines[0].Quantity)
			assert.InDelta(t, 1.5, lines[0].SupplierUnitPrice, 1e-9, "the snapshot's price, halved by the HIT multiplier")
			assert.Equal(t, model.BillingMeterOutput, lines[1].Meter)
			assert.Equal(t, float64(6), lines[1].Quantity)
			assert.InDelta(t, 6.0, lines[1].SupplierUnitPrice, 1e-9)
			for i, list := range tc.list {
				require.NotNil(t, lines[i].ListUnitPrice)
				assert.Equal(t, list, *lines[i].ListUnitPrice, "the list price, before the HIT multiplier")
				assert.Contains(t, string(lines[i].Attrs), `"cache_hit":true`)
			}
			assert.InDelta(t, 0.054, row.Cost, 1e-12)
			assertLinesAddUpTo(t, &row, lines)
		})
	}
}

// Through the response cache itself, the cache middleware and its biller
// around the real non-stream chat handler. The request that fills the entry
// is priced by a context-tier rule and says so with the list prices; the
// entry keeps them, and the HIT's lines are priced at the snapshot and name
// the mapping's list prices — each token meter of the answer on a line of its
// own, cache reads and writes included. A route no rule priced fills an entry
// that says nothing about them, and its HIT's lines name the snapshot, as
// they always did.
func TestCacheHit_LinesFollowTheEntryThroughTheCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		route func(t *testing.T, p provider.Provider) *router.RouteResult
		price float64 // the snapshot's input price; the mapping's list prices are 2 / 8
		list  float64 // what the input line names as its list price
	}{
		{"an answer a pricing rule priced", tieredRoute, 4, 2},
		{"an answer at list", func(t *testing.T, p provider.Provider) *router.RouteResult {
			return cachePricingRoutes(p, "")[0]
		}, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				c.Set("request_id", fmt.Sprintf("req-through-cache-%d", seq))
				c.Next()
			})
			r.Use(middleware.Cache(cacheSvc, cp, nil, NewCacheHitBiller(h.usageSvc), nil))
			r.POST("/v1/chat/completions", func(c *gin.Context) {
				var req domain.OpenAIRequest
				require.NoError(t, json.NewDecoder(c.Request.Body).Decode(&req))
				h.handleNonStream(c, []*router.RouteResult{tc.route(t, p)}, &req, nil, 0, time.Now(), "")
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

			waitForUsageRows(t, db, 2)
			var hit model.UsageLog
			require.NoError(t, db.Where("cache_hit = ?", true).First(&hit).Error, "the HIT has its row")
			require.Equal(t, "req-through-cache-2", hit.RequestID)
			lines := linesOfUsageRow(t, db, hit.RequestID)
			require.Len(t, lines, 4, "the HIT bills the cached input, its cache reads and writes, and the output, each at the snapshot's price")
			// The answer's usage counts 40 cache reads and 10 cache writes among
			// its 100 input tokens. No cache pricing is configured here, so each
			// of the three bills at the snapshot's input price, as the filling
			// request's own lines did.
			assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterInput), cachePricingInTok-cachePricingRead-cachePricingWrite, tc.price, tc.list)
			assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheRead), cachePricingRead, tc.price, tc.list)
			assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite), cachePricingWrite, tc.price, tc.list)
			assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), cachePricingOutTok, cachePricingOutPrice, cachePricingOutPrice)
			assertLinesAddUpTo(t, &hit, lines)
		})
	}
}

// The cached lanes hand the response cache the mapping's list prices behind
// the effective ones they publish with a non-stream answer, where a pricing
// rule priced the route: the chat lane off the route, the messages lane off
// the ledger record its result carries. A route no rule priced says nothing —
// its effective prices already are the list prices.
func TestNonStreamUsage_PublishesTheListPricesForTheResponseCache(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	listPrices := func(t *testing.T, c *gin.Context) (in, out float64, ok bool) {
		t.Helper()
		v, ok := c.Get("list_input_price")
		if !ok {
			_, other := c.Get("list_output_price")
			require.False(t, other, "both list prices or neither")
			return 0, 0, false
		}
		o, _ := c.Get("list_output_price")
		return v.(float64), o.(float64), true
	}

	for _, tc := range []struct {
		name   string
		route  func(t *testing.T, p provider.Provider) *router.RouteResult
		price  float64 // the effective input price
		priced bool    // a rule priced the route
	}{
		{"priced by a rule", tieredRoute, 4, true},
		{"at list", func(t *testing.T, p provider.Provider) *router.RouteResult {
			return cachePricingRoutes(p, "")[0]
		}, 2, false},
	} {
		t.Run("chat, "+tc.name, func(t *testing.T) {
			db := chatLinesDB(t)
			p := &linesChatUpstream{usage: cachePricingUsage()}
			h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Set("request_id", "req-chat-list-prices")
			h.handleNonStream(c, []*router.RouteResult{tc.route(t, p)},
				&domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			// The handler writes its row off the request: see it land before the
			// database goes with the test.
			waitForUsageRows(t, db, 1)

			assert.Equal(t, tc.price, c.GetFloat64("input_price"))
			in, out, ok := listPrices(t, c)
			assert.Equal(t, tc.priced, ok, "the list prices are said where a rule moved the price off the list")
			if ok {
				assert.Equal(t, 2.0, in)
				assert.Equal(t, 8.0, out)
			}
		})
	}
	t.Run("messages, priced by a rule", func(t *testing.T) {
		// The record the gateway service writes for a priced route.
		p := &linesChatUpstream{usage: cachePricingUsage()}
		route := tieredRoute(t, p)
		route.Reprice(cachePricingInTok)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		publishNonStreamUsage(c, &service.ChatResult{InputTokens: cachePricingInTok, OutputTokens: cachePricingOutTok,
			InputPrice: route.InputPrice, OutputPrice: route.OutputPrice, PricingDetail: route.PricingDetail(cachePricingInTok),
			CachePricing: service.AnthropicCachePricing})

		assert.Equal(t, 4.0, c.GetFloat64("input_price"))
		in, out, ok := listPrices(t, c)
		require.True(t, ok)
		assert.Equal(t, 2.0, in)
		assert.Equal(t, 8.0, out)
	})
	t.Run("messages, at list", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		publishNonStreamUsage(c, &service.ChatResult{InputTokens: 10, OutputTokens: 5, InputPrice: 2, OutputPrice: 8,
			CachePricing: service.AnthropicCachePricing})

		_, _, ok := listPrices(t, c)
		assert.False(t, ok, "no pricing record: the prices are the list prices")
	})
}
