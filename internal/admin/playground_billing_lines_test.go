package admin

// The playground's cost chains, end to end: each writes its row through the
// usage service on a database that has the billing-lines table, and the row's
// lines are read back and held to their rule — they add up to the row — and
// to what each chain charges for. The fixtures are those of the playground's
// own usage tests; withLinesTable gives their database the lines table before
// the first write.

import (
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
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
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// withLinesTable gives a playground fixture's database the billing-lines
// table. The repo looks for it when the first row is written, so a fixture
// built without it writes lines from here on.
func withLinesTable(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	require.NoError(t, db.AutoMigrate(&model.UsageBillingLine{}))
	return db
}

// playgroundRowOf waits for the one usage row the playground wrote, whatever
// its route type.
func playgroundRowOf(t *testing.T, db *gorm.DB) model.UsageLog {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var logs []model.UsageLog
		require.NoError(t, db.Order("id").Find(&logs).Error)
		if len(logs) == 1 {
			return logs[0]
		}
		require.LessOrEqual(t, len(logs), 1, "exactly one playground row expected")
		if time.Now().After(deadline) {
			t.Fatal("the playground request was not recorded in usage_logs")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// playgroundLinesOf is the lines of the row, by its event; empty when it has
// none.
func playgroundLinesOf(t *testing.T, db *gorm.DB, row model.UsageLog) []model.UsageBillingLine {
	t.Helper()
	require.NotNil(t, row.EventID, "the row has an event")
	var lines []model.UsageBillingLine
	require.NoError(t, db.Where("event_id = ?", *row.EventID).Order("line_no").Find(&lines).Error)
	return lines
}

// assertLinesSumToRow is the rule the lines are held to: their supplier
// amounts add up to the row's cost and their customer amounts to its billable
// cost, to the unit, and none of them is the unattributed remainder.
func assertLinesSumToRow(t *testing.T, row model.UsageLog, lines []model.UsageBillingLine) {
	t.Helper()
	require.NotEmpty(t, lines, "the row (cost %v) has billing lines", row.Cost)
	var supplier, customer float64
	for _, l := range lines {
		assert.NotEqual(t, model.BillingMeterUnattributed, l.Meter, "the meters explain the whole cost")
		supplier += l.SupplierAmount
		customer += l.CustomerAmount
	}
	assert.InDelta(t, row.Cost, supplier, 1e-8, "the supplier amounts add up to the row's cost")
	assert.InDelta(t, row.BillableCost, customer, 1e-8, "the customer amounts add up to what the customer pays")
}

// pgLineOf is the one line of the set with that meter, with what it says.
func pgLineOf(t *testing.T, lines []model.UsageBillingLine, meter string, quantity, price, list float64) {
	t.Helper()
	for _, l := range lines {
		if l.Meter != meter {
			continue
		}
		assert.Equal(t, quantity, l.Quantity, "%s quantity", meter)
		assert.InDelta(t, price, l.SupplierUnitPrice, 1e-12, "%s effective price", meter)
		require.NotNil(t, l.ListUnitPrice, "%s list price", meter)
		assert.InDelta(t, list, *l.ListUnitPrice, 1e-12, "%s list price", meter)
		return
	}
	t.Fatalf("no %s line among %v", meter, lines)
}

// newLinesPlayground is the playground's own fixture with a database that has
// the lines table, the provider of the caller's choice, and — where a test
// prices under a rule — a pricing-rule source. The mapping is pgCacheModelRepo's:
// 0.01 in / 0.03 out per 1K.
func newLinesPlayground(t *testing.T, up provider.Provider, extra string, pricer router.RoutePricer) (*PlaygroundHandler, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.UsageBillingLine{}))
	// :memory: is per connection; pin one or the async logUsage INSERT lands elsewhere.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	reg := provider.NewRegistry()
	reg.Register("fake", up)
	resolver := router.NewResolver(reg, &pgCacheModelRepo{extra: extra}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	resolver.SetRoutePricer(pricer)
	return NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)),
		nil, nil, nil, nil, nil), db
}

func pgHalf(v float64) *float64 { return &v }

// pgLinesPricer is a pricing-rule source with one rule: a volume tier that
// halves both prices, whatever the volume.
type pgLinesPricer struct{}

func (pgLinesPricer) PriceRoute(_ context.Context, _ int64, listIn, listOut float64, now time.Time) (*pricing.RoutePrice, error) {
	rule := pricing.Rule{ID: 5, Kind: pricing.KindVolumeTier, Period: pricing.PeriodMonthly, Min: 0, Max: -1, MultIn: pgHalf(0.5), MultOut: pgHalf(0.5)}
	return pricing.NewRoutePrice(listIn, listOut, []pricing.Rule{rule}, now, 0), nil
}

func pgChatProvider() provider.Provider {
	return &pgCacheChatProvider{pgStreamProvider{name: "fake"}}
}

// A playground chat row is priced like an API one: the cache tokens under the
// mapping's cache pricing. Its lines are the token meters at those prices —
// 1000 input tokens of which 600 read from the cache, 50 output, and on the
// stream path 200 more written to it.
func TestPlayground_Chat_BillingLinesFollowTheRow(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			h, db := newLinesPlayground(t, pgChatProvider(), `{"cache_read_multiplier":0.5}`, nil)
			c, w := playgroundContext(t, stream)
			if stream {
				h.StreamChat(c)
			} else {
				h.Chat(c)
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			lines := playgroundLinesOf(t, db, row)
			assert.Equal(t, pgCachePricedCost, row.Cost)
			if stream {
				// The 200 cache writes are part of the input and go at the input price: nothing on top.
				require.Len(t, lines, 4)
				pgLineOf(t, lines, model.BillingMeterInput, 200, 0.01, 0.01)
				pgLineOf(t, lines, model.BillingMeterCacheWrite, 200, 0.01, 0.01)
			} else {
				require.Len(t, lines, 3)
				pgLineOf(t, lines, model.BillingMeterInput, 400, 0.01, 0.01)
			}
			pgLineOf(t, lines, model.BillingMeterCacheRead, 600, 0.005, 0.01)
			pgLineOf(t, lines, model.BillingMeterOutput, 50, 0.03, 0.03)
			assertLinesSumToRow(t, row, lines)
		})
	}
}

// A playground row records no pricing record of its own. Under a pricing rule
// its prices are the rule's, and the lines still name the mapping's list
// prices: they are said on the entry's inputs, where an API row's lines would
// read them off the row's record.
func TestPlayground_Chat_BillingLinesUnderAPricingRule(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			h, db := newLinesPlayground(t, pgChatProvider(), `{"cache_read_multiplier":0.5}`, pgLinesPricer{})
			c, w := playgroundContext(t, stream)
			if stream {
				h.StreamChat(c)
			} else {
				h.Chat(c)
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			lines := playgroundLinesOf(t, db, row)
			assert.Empty(t, row.PricingDetail, "a playground row carries no pricing record")
			// Half of what the same request costs at list; the stream's cache writes add nothing.
			assert.InDelta(t, 0.00425, row.Cost, 1e-12)
			pgLineOf(t, lines, model.BillingMeterInput, map[bool]float64{false: 400, true: 200}[stream], 0.005, 0.01)
			pgLineOf(t, lines, model.BillingMeterCacheRead, 600, 0.0025, 0.01)
			pgLineOf(t, lines, model.BillingMeterOutput, 50, 0.015, 0.03)
			assertLinesSumToRow(t, row, lines)
		})
	}
}

// pgLinesContextPricer is a pricing-rule source with one rule: a context tier
// from 100 input tokens on, at 0.04 in / 0.08 out per 1K whatever the mapping's
// list prices are.
type pgLinesContextPricer struct{}

func (pgLinesContextPricer) PriceRoute(_ context.Context, _ int64, listIn, listOut float64, now time.Time) (*pricing.RoutePrice, error) {
	rule := pricing.Rule{ID: 6, Kind: pricing.KindContextTier, Min: 100, Max: -1, AbsIn: pgHalf(0.04), AbsOut: pgHalf(0.08)}
	return pricing.NewRoutePrice(listIn, listOut, []pricing.Rule{rule}, now, 0), nil
}

// A pricing rule's context tier is decided by the input tokens the upstream
// reports. Routing has no prompt size to go by for a playground request, so
// the tier only applies once the answer is back: the row, the budget charge
// and the lines follow the tier price, and the lines still name the list
// prices. 1000 input tokens of which 600 read from the cache at half price,
// 50 output: 400 × 0.04 + 600 × 0.02 + 50 × 0.08, over 1000 — the stream's 200
// cache writes are part of that input, at the input price.
func TestPlayground_Chat_ContextTierFollowsTheReportedTokens(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			h, db := newLinesPlayground(t, pgChatProvider(), `{"cache_read_multiplier":0.5}`, pgLinesContextPricer{})
			c, w := playgroundContext(t, stream)
			if stream {
				h.StreamChat(c)
			} else {
				h.Chat(c)
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			// The tier's: not the 0.0085 the same request costs at list.
			const tierCost = 0.032
			row := playgroundRowOf(t, db)
			lines := playgroundLinesOf(t, db, row)
			assert.InDelta(t, tierCost, row.Cost, 1e-12)
			// What the org budget is charged, and — the stream publishes its
			// prices before the first chunk, at routing — the repriced ones.
			assert.InDelta(t, tierCost, c.GetFloat64("cost"), 1e-12)
			assert.InDelta(t, 0.04, c.GetFloat64("input_price"), 1e-12)
			assert.InDelta(t, 0.08, c.GetFloat64("output_price"), 1e-12)

			if stream {
				require.Len(t, lines, 4)
				pgLineOf(t, lines, model.BillingMeterInput, 200, 0.04, 0.01)
				pgLineOf(t, lines, model.BillingMeterCacheWrite, 200, 0.04, 0.01)
			} else {
				require.Len(t, lines, 3)
				pgLineOf(t, lines, model.BillingMeterInput, 400, 0.04, 0.01)
			}
			pgLineOf(t, lines, model.BillingMeterCacheRead, 600, 0.02, 0.01)
			pgLineOf(t, lines, model.BillingMeterOutput, 50, 0.08, 0.03)
			assertLinesSumToRow(t, row, lines)
		})
	}
}

// pgLinesBlockedStreamProvider reports its usage first and then writes
// something the response guardrail stops.
type pgLinesBlockedStreamProvider struct{ pgStreamProvider }

func (p *pgLinesBlockedStreamProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: 1000, CompletionTokens: 50}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "SECRET"}}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// A stream the output guardrail stops was generated — and is billed. Its row
// follows the context tier on the tokens the upstream reported, as a delivered
// one's does: 1000 × 0.04 + 50 × 0.08 over 1000, not the 0.0115 at list.
func TestPlayground_StreamStoppedByTheGuardrail_ContextTierFollowsTheReportedTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, gs := pgRespGuardSetup(t, "incremental")
	withLinesTable(t, db)
	reg := provider.NewRegistry()
	reg.Register("fake", &pgLinesBlockedStreamProvider{pgStreamProvider{name: "fake"}})
	resolver := router.NewResolver(reg, &pgCacheModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	resolver.SetRoutePricer(pgLinesContextPricer{})
	h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)

	c, w := playgroundContext(t, true)
	c.Set("org_id", int64(7))
	h.StreamChat(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Contains(t, w.Body.String(), "guardrail_blocked")

	row := playgroundRowOf(t, db)
	lines := playgroundLinesOf(t, db, row)
	assert.InDelta(t, 0.044, row.Cost, 1e-12)
	pgLineOf(t, lines, model.BillingMeterInput, 1000, 0.04, 0.01)
	pgLineOf(t, lines, model.BillingMeterOutput, 50, 0.08, 0.03)
	assertLinesSumToRow(t, row, lines)
}

// The playground's Responses paths bill exactly like the gateway's handler: a
// relayed request under its tier and with its builtin tool priced, a
// translated one at the plain token cost under the cache pricing. The lines
// are the settlement's parts, the same as the gateway's.
func TestPlaygroundResponses_BillingLinesFollowTheRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	relayed := func(body string) provider.Provider {
		return &pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}, body: body}
	}
	for _, tc := range []struct {
		name       string
		body       string // the upstream's answer
		extra      string
		request    string
		wantCost   float64
		tool       bool    // web_search_call executed, at 10 a call
		in, read   float64 // quantities: plain input, cache reads; writes where the stream reports them
		writes     float64
		prices     [3]float64 // effective, per meter: input-class, cache reads, output
		lists      [2]float64 // list: input-class, output
		withPricer bool
	}{
		// Relayed: 0.0085 at 1.5x, plus the search.
		{"relayed, non-stream", pgRespObject, pgRespExtra, pgRespRequest, 10.01275, true, 400, 600, 0, [3]float64{0.015, 0.0075, 0.045}, [2]float64{0.01, 0.03}, false},
		{"relayed, stream", pgRespStream, pgRespExtra, `{"model":"test-model","input":"hi","stream":true,"service_tier":"priority","tools":[{"type":"web_search_call"}]}`, 10.01275, true, 400, 600, 0, [3]float64{0.015, 0.0075, 0.045}, [2]float64{0.01, 0.03}, false},
		// Translated: no tier and no tool reached the upstream.
		{"translated, non-stream", "", `{"service_tier_multipliers":{"priority":1.5},"tool_prices":{"web_search_call":10},"cache_read_multiplier":0.5}`, pgRespRequest, 0.0085, false, 400, 600, 0, [3]float64{0.01, 0.005, 0.03}, [2]float64{0.01, 0.03}, false},
		{"translated, stream", "", `{"cache_read_multiplier":0.5}`, `{"model":"test-model","input":"hi","stream":true}`, 0.0085, false, 200, 600, 200, [3]float64{0.01, 0.005, 0.03}, [2]float64{0.01, 0.03}, false},
		// Relayed under a pricing rule that halves the prices: the tier still applies on top.
		{"relayed, non-stream, under a pricing rule", pgRespObject, pgRespExtra, pgRespRequest, 10.006375, true, 400, 600, 0, [3]float64{0.0075, 0.00375, 0.0225}, [2]float64{0.01, 0.03}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pricer router.RoutePricer
			if tc.withPricer {
				pricer = pgLinesPricer{}
			}
			h, db := newLinesPlayground(t, relayed(tc.body), tc.extra, pricer)
			c, w := responsesContext(t, tc.request)
			h.Responses(c)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			lines := playgroundLinesOf(t, db, row)
			assert.InDelta(t, tc.wantCost, row.Cost, 1e-12)
			require.Len(t, lines, map[bool]int{false: 3, true: 4}[tc.tool]+map[bool]int{false: 0, true: 1}[tc.writes > 0])
			pgLineOf(t, lines, model.BillingMeterInput, tc.in, tc.prices[0], tc.lists[0])
			pgLineOf(t, lines, model.BillingMeterCacheRead, tc.read, tc.prices[1], tc.lists[0])
			if tc.writes > 0 {
				pgLineOf(t, lines, model.BillingMeterCacheWrite, tc.writes, tc.prices[0], tc.lists[0])
			}
			pgLineOf(t, lines, model.BillingMeterOutput, 50, tc.prices[2], tc.lists[1])
			for _, l := range lines {
				if l.Meter == model.BillingMeterBuiltinTool {
					require.True(t, tc.tool, "a tool line where no tool ran")
					pgLineOf(t, lines, model.BillingMeterBuiltinTool, 1, 10, 10)
				}
			}
			assertLinesSumToRow(t, row, lines)
		})
	}
}

// The context tier follows the reported tokens on the Responses paths too: a
// relayed request is billed at the tier's prices under its service tier, with
// its builtin tool priced, and the lines name the mapping's list prices.
func TestPlaygroundResponses_ContextTierFollowsTheReportedTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	relayed := func(body string) provider.Provider {
		return &pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}, body: body}
	}
	for _, tc := range []struct{ name, body, request string }{
		{"non-stream", pgRespObject, pgRespRequest},
		{"stream", pgRespStream, `{"model":"test-model","input":"hi","stream":true,"service_tier":"priority","tools":[{"type":"web_search_call"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db := newLinesPlayground(t, relayed(tc.body), pgRespExtra, pgLinesContextPricer{})
			c, w := responsesContext(t, tc.request)
			h.Responses(c)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			// The tier's 0.04 / 0.08 under the 1.5x service tier, plus the
			// search at 10: 400 × 0.06 + 600 × 0.03 + 50 × 0.12, over 1000.
			// At list the same request costs 10.01275.
			row := playgroundRowOf(t, db)
			lines := playgroundLinesOf(t, db, row)
			assert.InDelta(t, 10.048, row.Cost, 1e-12)
			require.Len(t, lines, 4)
			pgLineOf(t, lines, model.BillingMeterInput, 400, 0.06, 0.01)
			pgLineOf(t, lines, model.BillingMeterCacheRead, 600, 0.03, 0.01)
			pgLineOf(t, lines, model.BillingMeterOutput, 50, 0.12, 0.03)
			pgLineOf(t, lines, model.BillingMeterBuiltinTool, 1, 10, 10)
			assertLinesSumToRow(t, row, lines)
		})
	}
}

// A Responses stream cut before its terminal event reports no usage — it rides
// the terminal event. The turn is estimated, as the gateway's /v1/responses
// estimates a turn it has no usage for: the row carries the estimate, and its
// lines split it, each marked estimated.
func TestPlaygroundResponses_BillingLines_OfAnEstimatedTurn(t *testing.T) {
	h, db := newResponsesPlayground(t, pgRespCutStream, pgRespExtra)
	withLinesTable(t, db)
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true,"service_tier":"priority"}`)
	h.Responses(c)
	require.Equal(t, http.StatusOK, w.Code)

	row := playgroundRowOf(t, db)
	assert.True(t, row.TokensEstimated, "the row says its tokens are the gateway's estimate")
	assert.Equal(t, 1, row.InputTokens, "the input, as asked: token.Estimate(`\"hi\"`)")
	assert.Equal(t, 0, row.OutputTokens, "the cut stream carried no text")
	assert.Greater(t, row.Cost, 0.0, "the turn is priced like any other")
	lines := playgroundLinesOf(t, db, row)
	for _, l := range lines {
		assert.Contains(t, string(l.Attrs), `"estimated":true`, l.Meter)
	}
	assertLinesSumToRow(t, row, lines)
}

// pgLinesImageProvider generates as many images as asked for; the mapping
// prices them.
type pgLinesImageProvider struct{ pgStreamProvider }

func (p *pgLinesImageProvider) GenerateImage(_ context.Context, req *domain.ImageRequest, _ string) (*domain.ImageResponse, error) {
	data := make([]domain.ImageData, req.N)
	for i := range data {
		data[i] = domain.ImageData{B64JSON: "aW1hZ2U="}
	}
	return &domain.ImageResponse{Data: data}, nil
}

// Images generated in the playground are billed by the delivered piece, at
// the mapping's price for that size and quality; the line is the count at
// that price, which is also the list price.
func TestPlayground_ImageBillingLines(t *testing.T) {
	h, db := newLinesPlayground(t, &pgLinesImageProvider{pgStreamProvider{name: "fake"}}, `{"pricing":{"price":0.04}}`, nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/images", strings.NewReader(`{"model":"test-model","prompt":"a cat","n":2,"size":"1024x1024","quality":"standard"}`))
	c.Set("org_id", int64(7))
	h.ImageGenerate(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	row := playgroundRowOf(t, db)
	assert.Equal(t, "playground_image", row.RouteType)
	assert.InDelta(t, 0.08, row.Cost, 1e-12)
	lines := playgroundLinesOf(t, db, row)
	require.Len(t, lines, 1)
	pgLineOf(t, lines, model.BillingMeterImage, 2, 0.04, 0.04)
	assert.Contains(t, string(lines[0].Attrs), `"size":"1024x1024"`)
	assertLinesSumToRow(t, row, lines)
}

// pgLinesAudioProvider speaks a short body and transcribes to a transcript of
// a fixed length; the mapping prices both.
type pgLinesAudioProvider struct {
	pgStreamProvider
	duration float64
}

func (p *pgLinesAudioProvider) CreateSpeech(context.Context, *domain.SpeechRequest, string) (io.ReadCloser, string, error) {
	return io.NopCloser(strings.NewReader("audio")), "audio/mpeg", nil
}

func (p *pgLinesAudioProvider) Transcribe(context.Context, *domain.TranscriptionRequest, string) (*domain.TranscriptionResponse, error) {
	return &domain.TranscriptionResponse{Text: "hello there", Duration: p.duration}, nil
}

func (p *pgLinesAudioProvider) Translate(ctx context.Context, req *domain.TranscriptionRequest, key string) (*domain.TranscriptionResponse, error) {
	return p.Transcribe(ctx, req, key)
}

// Speech is billed by the character of input: the line is the count at the
// per-character price, which is also the list price.
func TestPlayground_SpeechBillingLines(t *testing.T) {
	h, db := newLinesPlayground(t, &pgLinesAudioProvider{pgStreamProvider: pgStreamProvider{name: "fake"}}, `{"pricing":{"price":0.0001}}`, nil)
	const input = "hello lines"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/audio/speech", strings.NewReader(`{"model":"test-model","input":"`+input+`","voice":"alloy"}`))
	c.Set("org_id", int64(7))
	h.TextToSpeech(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	row := playgroundRowOf(t, db)
	assert.InDelta(t, 0.0001*float64(len(input)), row.Cost, 1e-12)
	lines := playgroundLinesOf(t, db, row)
	require.Len(t, lines, 1)
	pgLineOf(t, lines, model.BillingMeterSpeechChar, float64(len(input)), 0.0001, 0.0001)
	assertLinesSumToRow(t, row, lines)
}

// Transcription is billed by the second of audio the upstream reports; with
// no duration reported there is no charge — and no line.
func TestPlayground_TranscriptionBillingLines(t *testing.T) {
	post := func(t *testing.T, h *PlaygroundHandler) {
		t.Helper()
		var body strings.Builder
		form := multipart.NewWriter(&body)
		require.NoError(t, form.WriteField("model", "test-model"))
		part, err := form.CreateFormFile("file", "a.wav")
		require.NoError(t, err)
		_, err = part.Write([]byte("RIFF----WAVE fake audio"))
		require.NoError(t, err)
		require.NoError(t, form.Close())
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/audio/transcriptions", strings.NewReader(body.String()))
		c.Request.Header.Set("Content-Type", form.FormDataContentType())
		c.Set("org_id", int64(7))
		h.Transcribe(c)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	}

	t.Run("six seconds of audio", func(t *testing.T) {
		h, db := newLinesPlayground(t, &pgLinesAudioProvider{pgStreamProvider: pgStreamProvider{name: "fake"}, duration: 6}, `{"pricing":{"price":0.002}}`, nil)
		post(t, h)
		row := playgroundRowOf(t, db)
		assert.InDelta(t, 0.012, row.Cost, 1e-12)
		lines := playgroundLinesOf(t, db, row)
		require.Len(t, lines, 1)
		pgLineOf(t, lines, model.BillingMeterTranscriptionSecond, 6, 0.002, 0.002)
		assertLinesSumToRow(t, row, lines)
	})

	t.Run("no duration reported", func(t *testing.T) {
		h, db := newLinesPlayground(t, &pgLinesAudioProvider{pgStreamProvider: pgStreamProvider{name: "fake"}}, `{"pricing":{"price":0.002}}`, nil)
		post(t, h)
		row := playgroundRowOf(t, db)
		assert.Zero(t, row.Cost)
		assert.Empty(t, playgroundLinesOf(t, db, row))
	})
}
