package handler

// Every chain through which a request ends up costing money, end to end from
// the handler: the row goes through the usage service and its billing lines
// are read back from the database. usage_billing_lines_test.go holds the
// cache-pricing chains of the two chat lanes and the response-cache HIT; this
// file holds the rest of the matrix — the service tiers, the pricing rules,
// the gateway-estimated tokens, the guardrail refusals and the four
// /v1/responses lanes with their builtin tools — so that each chain has a
// test of its own. Upstream usage is the cache-pricing fixture's on the chat
// lane: 100 input tokens (40 of them cache reads, 10 cache writes) and 50
// output tokens at ¥2 / ¥8 a thousand.

import (
	"context"
	"fmt"
	"io"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// linesOfEvent is the lines of a usage row, by the row's event.
func linesOfEvent(t *testing.T, db *gorm.DB, row *model.UsageLog) []model.UsageBillingLine {
	t.Helper()
	require.NotNil(t, row.EventID, "the row has an event")
	var lines []model.UsageBillingLine
	require.NoError(t, db.Where("event_id = ?", *row.EventID).Order("line_no").Find(&lines).Error)
	require.NotEmpty(t, lines, "the row (cost %v) has billing lines", row.Cost)
	return lines
}

// lineByMeterOf is the one line of the set with that meter.
func lineByMeterOf(t *testing.T, lines []model.UsageBillingLine, meter string) model.UsageBillingLine {
	t.Helper()
	for _, l := range lines {
		if l.Meter == meter {
			return l
		}
	}
	t.Fatalf("no %s line among %v", meter, lines)
	return model.UsageBillingLine{}
}

// assertPriced is what a line says: how much, at what price, and what the
// price was before any adjustment.
func assertPriced(t *testing.T, l model.UsageBillingLine, quantity, price, list float64) {
	t.Helper()
	assert.Equal(t, quantity, l.Quantity, "%s quantity", l.Meter)
	assert.InDelta(t, price, l.SupplierUnitPrice, 1e-12, "%s effective price", l.Meter)
	require.NotNil(t, l.ListUnitPrice, "%s list price", l.Meter)
	assert.InDelta(t, list, *l.ListUnitPrice, 1e-12, "%s list price", l.Meter)
}

// linesChatUpstream answers chat completions — non-stream and stream alike —
// with the usage of the test's choosing, and names the service tier it says
// it served at. With noUsage it reports none, as engines that leave usage out
// do: the gateway then estimates.
type linesChatUpstream struct {
	usage domain.OpenAIUsage
	tier  string
	// noUsage: the upstream reports none, as engines that leave usage out do
	// (the gateway then estimates, from content).
	noUsage bool
	// content is the answer's text; "ok" when empty.
	content string
}

func (p *linesChatUpstream) text() string {
	if p.content == "" {
		return "ok"
	}
	return p.content
}

func (p *linesChatUpstream) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	resp := &domain.OpenAIResponse{
		Choices:     []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: p.text()}}},
		ServiceTier: p.tier,
	}
	if !p.noUsage {
		resp.Usage = p.usage
	}
	return resp, nil
}

func (p *linesChatUpstream) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	go func() {
		defer close(ch)
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: p.text()}}}, ServiceTier: p.tier}}
		if !p.noUsage {
			ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{ServiceTier: p.tier, Usage: &domain.OpenAIChunkUsage{
				PromptTokens: p.usage.PromptTokens, CompletionTokens: p.usage.CompletionTokens,
				PromptTokensDetails: p.usage.PromptTokensDetails, CacheCreationTokens: p.usage.CacheCreationTokens,
			}}}
		}
		ch <- domain.SSEChunk{Done: true}
	}()
	return ch, nil
}

func (p *linesChatUpstream) Name() string { return "lines-chat" }

// chatThrough drives one chat completion through a chat handler — the stream
// one or the non-stream one — on a database with the lines table, checks the
// row's lines add up to it, and returns the row with them.
func chatThrough(t *testing.T, p provider.Provider, route *router.RouteResult, prompt string, stream bool) (*model.UsageLog, []model.UsageBillingLine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := chatLinesDB(t)
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("request_id", "req-chat")
	req := &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: prompt}}}
	if stream {
		req.Stream = true
		c.Request.Header.Set("Accept", "text/event-stream")
		h.handleStream(c, []*router.RouteResult{route}, req, nil, 0, time.Now(), "")
	} else {
		h.handleNonStream(c, []*router.RouteResult{route}, req, nil, 0, time.Now(), "")
	}
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1)
	lines := linesOfUsageRow(t, db, "req-chat")
	assertLinesAddUpTo(t, &rows[0], lines)
	return &rows[0], lines
}

// A chat answer carries the service tier the upstream served it at, and the
// mapping's price for that tier multiplies the token cost — on every token
// meter, the cache ones too. The list price stays the mapping's.
func TestOpenAIChat_BillingLinesUnderAServiceTier(t *testing.T) {
	const extra = `{"cache_read_multiplier":0.5,"service_tier_multipliers":{"priority":2,"flex":0.5}}`
	for _, tc := range []struct {
		tier string
		mult float64
	}{{"priority", 2}, {"flex", 0.5}} {
		for _, stream := range []bool{false, true} {
			name := tc.tier + ", non-stream"
			if stream {
				name = tc.tier + ", stream"
			}
			t.Run(name, func(t *testing.T) {
				m := tc.mult
				p := &linesChatUpstream{usage: cachePricingUsage(), tier: tc.tier}
				row, lines := chatThrough(t, p, cachePricingRoutes(p, extra)[0], "hi", stream)

				assert.Equal(t, tc.tier, row.ServiceTier)
				// (0.2 + 0.4 at list) less the 0.04 the cache reads save, times the tier's price.
				assert.InDelta(t, 0.56*m, row.Cost, 1e-12)
				require.Len(t, lines, 4)
				assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterInput), 50, 2*m, 2)
				assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheRead), 40, m, 2)
				assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite), 10, 2*m, 2)
				assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), 50, 8*m, 8)
			})
		}
	}
}

// A pricing rule moves the effective price off the mapping's list price. The
// row keeps the pricing record, and the lines keep both prices: the effective
// one they were charged at, and the list one.
func TestOpenAIChat_BillingLinesUnderPricingRules(t *testing.T) {
	half := pricing.Rule{ID: 3, Kind: pricing.KindVolumeTier, Period: pricing.PeriodDaily, Min: 0, Max: -1, MultIn: tierFp(0.5), MultOut: tierFp(0.5)}
	for _, tc := range []struct {
		name              string
		route             func(t *testing.T, p provider.Provider) *router.RouteResult
		priceIn, priceOut float64 // effective, per 1000; the mapping's list prices are 2 / 8
		ruleID            int64
	}{
		// 100 actual input tokens is the long tier of tieredRoute: 4 / 8.
		{"a context tier's absolute price", tieredRoute, 4, 8, 2},
		{"a volume tier's multiplier", func(t *testing.T, p provider.Provider) *router.RouteResult {
			return &router.RouteResult{Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{}, ModelID: 42,
				InputPrice: 1, OutputPrice: 4, Pricing: pricing.NewRoutePrice(2, 8, []pricing.Rule{half}, time.Now(), 0)}
		}, 1, 4, 3},
	} {
		for _, stream := range []bool{false, true} {
			name := tc.name + ", non-stream"
			if stream {
				name = tc.name + ", stream"
			}
			t.Run(name, func(t *testing.T) {
				p := &linesChatUpstream{usage: cachePricingUsage()}
				row, lines := chatThrough(t, p, tc.route(t, p), "hi", stream)

				assert.InDelta(t, 100*tc.priceIn/1000+50*tc.priceOut/1000, row.Cost, 1e-12)
				require.NotEmpty(t, row.PricingDetail, "the row keeps the pricing record")
				require.Len(t, lines, 4)
				// The mapping's cache pricing is the default one: its cache tokens go at the input price.
				for _, meter := range []string{model.BillingMeterInput, model.BillingMeterCacheRead, model.BillingMeterCacheWrite} {
					l := lineByMeterOf(t, lines, meter)
					assertPriced(t, l, map[string]float64{model.BillingMeterInput: 50, model.BillingMeterCacheRead: 40, model.BillingMeterCacheWrite: 10}[meter], tc.priceIn, 2)
					assert.Contains(t, string(l.Rules), fmt.Sprintf(`"rule_id":%d`, tc.ruleID), "the line says which rule priced it")
				}
				assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), 50, tc.priceOut, 8)
			})
		}
	}
}

// An upstream that reports no usage: the gateway estimates the tokens and the
// row says so. The lines are those estimates at the mapping's prices, each
// marked estimated.
func TestOpenAIChat_BillingLinesOfEstimatedTokens(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			// The estimate is a quarter of the characters: a text long enough to count.
			p := &linesChatUpstream{noUsage: true, content: "here is a short summary of the document"}
			row, lines := chatThrough(t, p, cachePricingRoutes(p, `{"cache_read_multiplier":0.5}`)[0], "please summarize the billing document for me", stream)

			assert.True(t, row.TokensEstimated, "the row says its tokens are the gateway's estimate")
			require.Positive(t, row.InputTokens)
			require.Positive(t, row.OutputTokens)
			require.Len(t, lines, 2, "no cache was reported: input and output only")
			for _, l := range lines {
				assert.Contains(t, string(l.Attrs), `"estimated":true`, l.Meter)
			}
			assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterInput), float64(row.InputTokens), 2, 2)
			assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), float64(row.OutputTokens), 8, 8)
		})
	}
}

// A response the output guardrail refuses was still generated — and billed.
// The refusal's row carries the tokens and the cost all the same, and its
// lines split them exactly as a delivered answer's would: under the tier the
// upstream served at, with the prompt cache priced.
func TestOpenAIGuardrailRefusal_BillingLinesFollowTheRow(t *testing.T) {
	const extra = `{"cache_read_multiplier":0.5,"service_tier_multipliers":{"priority":2}}`
	db := chatLinesDB(t)
	p := &linesChatUpstream{usage: cachePricingUsage(), tier: "priority"}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("request_id", "req-refused")
	h.refuseNonStream(c, &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}},
		cachePricingRoutes(p, extra)[0], &service.FallbackResult{}, &domain.OpenAIResponse{ServiceTier: "priority", Usage: cachePricingUsage()},
		time.Now(), "", 0, blockedByGuardrail("no-secrets"))
	require.Equal(t, http.StatusBadRequest, w.Code, "the refusal is the guardrail's answer")

	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, http.StatusBadRequest, rows[0].StatusCode)
	assert.True(t, rows[0].GuardrailTriggered)
	assert.Equal(t, "no-secrets", rows[0].GuardrailRule)
	assert.InDelta(t, 1.12, rows[0].Cost, 1e-12, "generated and billed, at the tier's price")
	lines := linesOfUsageRow(t, db, "req-refused")
	require.Len(t, lines, 4)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterInput), 50, 4, 2)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheRead), 40, 2, 2)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite), 10, 4, 2)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), 50, 16, 8)
	assertLinesAddUpTo(t, &rows[0], lines)
}

// The same on the Anthropic-inbound lane: a refused answer is billed at
// Anthropic's cache prices, and its lines are the five of a delivered one.
func TestAnthropicGuardrailRefusal_BillingLinesFollowTheRow(t *testing.T) {
	db := chatLinesDB(t)
	h := &AnthropicHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Set("request_id", "req-anthropic-refused")
	c.Set("api_key", &model.APIKey{ID: 42})
	h.refuseNonStream(c, &domain.AnthropicRequest{Model: "test-model"}, &service.ChatResult{
		InputTokens: 1000, OutputTokens: 100, InputPrice: 0.01, OutputPrice: 0.03,
		CacheReadTokens: 400, CacheCreationTokens: 300, CacheCreation1hTokens: 100,
		CachePricing: service.AnthropicCachePricing, ProviderName: "fake", ModelUsed: "fake-model",
	}, time.Now(), "", blockedByGuardrail("no-secrets"))
	require.Equal(t, http.StatusBadRequest, w.Code)

	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, http.StatusBadRequest, rows[0].StatusCode)
	// 0.013 at list − 0.0036 (reads) + 0.0005 (5-minute writes) + 0.001 (1-hour writes)
	assert.InDelta(t, 0.0109, rows[0].Cost, 1e-12)
	lines := linesOfUsageRow(t, db, "req-anthropic-refused")
	require.Len(t, lines, 5)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterInput), 300, 0.01, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheRead), 400, 0.001, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite), 200, 0.0125, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite1h), 100, 0.02, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), 100, 0.03, 0.03)
	assertLinesAddUpTo(t, &rows[0], lines)
}

// linesResponsesUpstream is a Responses-capable upstream: it answers with one
// fixed response — as the JSON body, or relayed as the stream's terminal
// response.completed event.
type linesResponsesUpstream struct{ response string }

func (p *linesResponsesUpstream) ResponsesWithHeader(_ context.Context, body []byte, _ string) (io.ReadCloser, int, http.Header, error) {
	if strings.Contains(string(body), `"stream":true`) {
		sse := "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
			"event: response.completed\ndata: " + fmt.Sprintf(`{"type":"response.completed","response":%s}`, p.response) + "\n\n"
		return io.NopCloser(strings.NewReader(sse)), http.StatusOK, nil, nil
	}
	return io.NopCloser(strings.NewReader(p.response)), http.StatusOK, nil, nil
}

func (p *linesResponsesUpstream) Responses(ctx context.Context, body []byte, key string) (io.ReadCloser, int, error) {
	rc, status, _, err := p.ResponsesWithHeader(ctx, body, key)
	return rc, status, err
}

func (p *linesResponsesUpstream) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, errResponsesNoStreamRoute
}

func (p *linesResponsesUpstream) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, errResponsesNoStreamRoute
}

func (p *linesResponsesUpstream) Name() string { return "lines-responses" }

// One Responses answer, served at the priority tier, with a web search
// executed: 1000 input tokens of which 400 were cache reads, 500 output.
const linesResponsesAnswer = `{"id":"resp_1","object":"response","status":"completed","service_tier":"priority",` +
	`"output":[{"type":"web_search_call","id":"ws_1","status":"completed"},{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],` +
	`"usage":{"input_tokens":1000,"output_tokens":500,"input_tokens_details":{"cached_tokens":400}}}`

// /v1/responses reaches the upstream two ways — relayed verbatim to a
// Responses-capable one, or translated to chat completions — and each streams
// or not. All four write the row through one settlement, and the lines are
// the settlement's parts: the token meters under the tier a relayed request
// was served at (a translation drops the tier, so there is none) and at the
// mapping's cache price, and one line per type of builtin tool executed, at
// its per-call price outside the tier.
func TestResponses_BillingLinesFollowTheRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const translatedExtra = `{"service_tier_multipliers":{"priority":1.5},"cache_read_multiplier":0.5}`
	translatedUsage := domain.OpenAIUsage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 400}}
	// token: quantity, effective price, list price — per meter.
	tokens := func(in, read, out float64) map[string][3]float64 {
		return map[string][3]float64{
			model.BillingMeterInput:     {600, in, 0.003},
			model.BillingMeterCacheRead: {400, read, 0.003},
			model.BillingMeterOutput:    {500, out, 0.006},
		}
	}
	for _, tc := range []struct {
		name       string
		extra      string
		prov       provider.Provider
		stream     bool
		wantTier   string
		wantCost   float64
		wantTokens map[string][3]float64
		wantTool   bool // web_search_call executed, at 10 a call
	}{
		// Relayed: the tier at 1.5x and the cache reads at half price: 0.0054, plus the search.
		{"relayed, non-stream", pricedResponsesExtra, &linesResponsesUpstream{linesResponsesAnswer}, false, "priority", 10.0081, tokens(0.0045, 0.00225, 0.009), true},
		{"relayed, stream", pricedResponsesExtra, &linesResponsesUpstream{linesResponsesAnswer}, true, "priority", 10.0081, tokens(0.0045, 0.00225, 0.009), true},
		// Translated: no tier reached the upstream; the cache reads are still at half price.
		{"translated, non-stream", translatedExtra, &linesChatUpstream{usage: translatedUsage, tier: "priority"}, false, "", 0.0054, tokens(0.003, 0.0015, 0.006), false},
		{"translated, stream", translatedExtra, &linesChatUpstream{usage: translatedUsage, tier: "priority"}, true, "", 0.0054, tokens(0.003, 0.0015, 0.006), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := newUsageSvcWithLines(t)
			h := NewResponsesHandler(newPricedResponsesResolver(t, tc.extra, tc.prov), svc, nil, nil, nil, nil, nil)
			body := pricedResponsesTieredBody
			if tc.stream {
				body = strings.Replace(pricedResponsesTieredBody, `"input":"hi"`, `"input":"hi","stream":true`, 1)
			}
			w, budgetCost, _ := doResponsesRequestCapturingCost(t, h, body)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			rows := waitForUsageRows(t, db, 1)
			require.Len(t, rows, 1)
			assert.InDelta(t, tc.wantCost, budgetCost, 1e-12, "the budget is charged the priced cost")
			assert.InDelta(t, tc.wantCost, rows[0].Cost, 1e-12, "and the ledger row holds the same number")
			assert.Equal(t, tc.wantTier, rows[0].ServiceTier)
			lines := linesOfEvent(t, db, &rows[0])
			for meter, want := range tc.wantTokens {
				assertPriced(t, lineByMeterOf(t, lines, meter), want[0], want[1], want[2])
			}
			var toolLine *model.UsageBillingLine
			for i := range lines {
				if lines[i].Meter == model.BillingMeterBuiltinTool {
					toolLine = &lines[i]
				}
			}
			require.Equal(t, tc.wantTool, toolLine != nil, "a builtin tool line where a tool ran")
			if tc.wantTool {
				assertPriced(t, *toolLine, 1, 10, 10)
				assert.Equal(t, "call", toolLine.Unit)
				assert.Contains(t, string(toolLine.Attrs), `"tool":"web_search_call"`)
			}
			wantCount := len(tc.wantTokens)
			if tc.wantTool {
				wantCount++
			}
			assert.Len(t, lines, wantCount)
			assertLinesAddUpTo(t, &rows[0], lines)
		})
	}
}

// A 2xx Responses answer the upstream reported no usage for is estimated, as
// a chat answer is: the row says so, and its lines carry the mark.
func TestResponses_BillingLinesOfEstimatedTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvcWithLines(t)
	answer := `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"here is a short summary of the document"}]}]}`
	h := NewResponsesHandler(newPricedResponsesResolver(t, `{"supports_responses":true}`, &linesResponsesUpstream{answer}), svc, nil, nil, nil, nil, nil)
	w, _, _ := doResponsesRequestCapturingCost(t, h, `{"model":"test-model","input":"please summarize the billing document for me"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].TokensEstimated)
	require.Positive(t, rows[0].InputTokens)
	require.Positive(t, rows[0].OutputTokens)
	lines := linesOfEvent(t, db, &rows[0])
	require.Len(t, lines, 2)
	for _, l := range lines {
		assert.Contains(t, string(l.Attrs), `"estimated":true`, l.Meter)
	}
	assertLinesAddUpTo(t, &rows[0], lines)
}

// linesPricer is a pricing-rule source with one rule of the test's choosing.
type linesPricer struct{ rules []pricing.Rule }

func (p linesPricer) PriceRoute(_ context.Context, _ int64, listIn, listOut float64, now time.Time) (*pricing.RoutePrice, error) {
	return pricing.NewRoutePrice(listIn, listOut, p.rules, now, 0), nil
}

// The Anthropic-inbound lane goes through the gateway service: the pricing
// rule is applied where the route is priced and re-run with the tokens the
// upstream reported, and the pricing record reaches the row from there. A
// volume-tier rule halving both prices: the row costs half of the list, and
// its lines keep the list prices next to the halved effective ones.
func TestMessages_BillingLinesUnderAPricingRule(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := chatLinesDB(t)
	reg := provider.NewRegistry()
	reg.Register("fake", &ttlSplitProvider{fakeNonStreamProvider{name: "retest"}})
	resolver := router.NewResolver(reg, &ttlPricedModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	resolver.SetRoutePricer(linesPricer{rules: []pricing.Rule{
		{ID: 5, Kind: pricing.KindVolumeTier, Period: pricing.PeriodMonthly, Min: 0, Max: -1, MultIn: tierFp(0.5), MultOut: tierFp(0.5)},
	}})
	h := &AnthropicHandler{
		svc:      service.NewGatewayService(resolver, nil, nil, nil, nil),
		resolver: resolver,
		usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)),
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Set("request_id", "req-messages-rule")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test-model","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`))
	h.HandleMessages(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1)
	// 0.0109 at list, halved by the rule.
	assert.InDelta(t, 0.00545, rows[0].Cost, 1e-12)
	require.NotEmpty(t, rows[0].PricingDetail, "the gateway service's pricing record is on the row")
	lines := linesOfUsageRow(t, db, "req-messages-rule")
	require.Len(t, lines, 5)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterInput), 300, 0.005, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheRead), 400, 0.0005, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite), 200, 0.00625, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterCacheWrite1h), 100, 0.01, 0.01)
	assertPriced(t, lineByMeterOf(t, lines, model.BillingMeterOutput), 100, 0.015, 0.03)
	assertLinesAddUpTo(t, &rows[0], lines)
}

// pricedEntryForSpool is a cache-priced chat row as a handler submits it:
// 10000 input tokens of which 8000 were read and 1000 written (400 of them
// for an hour), 500 output, at ¥2 / ¥10 a thousand under Anthropic's cache
// prices.
func pricedEntryForSpool(id string) *service.UsageEntry {
	entry := &service.UsageEntry{
		GinRequestID: id, EventID: "evt-" + id, RouteType: "openai", ModelUsed: "m", StatusCode: 200, PriceMultiplier: 1.2,
		InputTokens: 10000, OutputTokens: 500, CacheReadTokens: 8000, CacheCreationTokens: 1000, CacheCreation1hTokens: 400,
		InputPrice: 2, OutputPrice: 10,
	}
	cc := service.AnthropicCachePricing.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost, &cc.Discount
	entry.PricingInputs = service.TokenPricingInputs(service.AnthropicCachePricing, 1)
	return entry
}

// A row whose write fails while the disk spool is armed is held by the spool
// and written by the replay once the database is back. What the spool holds
// is the entry with its pricing inputs, so the replayed row takes the lines
// of one written straight away. Not parallel: it arms the process-wide spool.
func TestUsageSpool_ReplayWritesTheBillingLines(t *testing.T) {
	spool := armUsageSpool(t)
	svc, db := newUsageSvcWithLines(t)

	// The outage: the usage table is gone when the row is submitted.
	require.NoError(t, db.Exec("DROP TABLE usage_logs").Error)
	submitUsageEntryFunc(svc, pricedEntryForSpool("spilled"), nil)
	usageFallbackTasks.Wait()
	assert.EqualValues(t, 1, spool.Pending(), "the spool holds the row")

	// The database is back: a row written now takes its lines at once.
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	require.NoError(t, svc.LogChecked(t.Context(), pricedEntryForSpool("direct")))

	// The replay writes the held row through the usage service.
	flushed := spool.Replay(func(entries []*service.UsageEntry) error {
		return svc.LogBatchChecked(t.Context(), entries)
	}, 200)
	require.Equal(t, 1, flushed)
	spool.Compact()
	assert.Zero(t, spool.Pending(), "the row left the spool once it was written")

	var rows []model.UsageLog
	require.NoError(t, db.Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	direct, spilled := linesOfUsageRow(t, db, "direct"), linesOfUsageRow(t, db, "spilled")
	require.Len(t, direct, 5)
	require.Len(t, spilled, len(direct))
	for i := range direct {
		d, s := direct[i], spilled[i]
		assert.Equal(t, d.Meter, s.Meter)
		assert.Equal(t, d.Quantity, s.Quantity)
		assert.Equal(t, d.SupplierUnitPrice, s.SupplierUnitPrice)
		assert.Equal(t, d.ListUnitPrice == nil, s.ListUnitPrice == nil)
		if d.ListUnitPrice != nil {
			assert.Equal(t, *d.ListUnitPrice, *s.ListUnitPrice, d.Meter)
		}
		assert.Equal(t, d.SupplierAmount, s.SupplierAmount)
		assert.Equal(t, d.CustomerAmount, s.CustomerAmount)
		assert.Equal(t, string(d.Rules), string(s.Rules))
		assert.Equal(t, string(d.Attrs), string(s.Attrs))
	}
	for i := range rows {
		assertLinesAddUpTo(t, &rows[i], linesOfUsageRow(t, db, rows[i].RequestID))
	}
}
