package admin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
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

// The playground's Responses paths used to write their row with no token counts and
// no cost. They now record what the upstream reported and bill it exactly like the
// gateway's /v1/responses handler (shared service.ResponsesSettlement): prompt-cache
// pricing from the mapping, and — for a passthrough, whose body the upstream did
// receive — the service tier and the builtin tool prices. A translation drops the
// tier and the tools, so it records neither.
//
// Fixture: 1000 in / 50 out, 600 of the input read from the cache, 12 reasoning tokens;
// the mapping (pgCacheModelRepo) prices 0.01 in / 0.03 out per 1K, cache reads at 0.5x.
//
//	token cost = 400×0.01/1000 + 600×0.01/1000×0.5 + 50×0.03/1000 = 0.0085
//	list cost  = 0.0115  → discount 0.003
const (
	pgRespTokenCost = 0.0085
	pgRespDiscount  = 0.003
	pgRespTierMult  = 1.5
	pgRespToolPrice = 10.0
)

// pgRespUsage is the usage block both upstream shapes report.
const pgRespUsage = `"usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050,` +
	`"input_tokens_details":{"cached_tokens":600},"output_tokens_details":{"reasoning_tokens":12}}`

// pgRespObject is a completed Responses object on one line (an SSE data: payload cannot wrap).
const pgRespObject = `{"id":"resp_1","object":"response","status":"completed","model":"fake-model","output":[{"type":"reasoning"},{"type":"web_search_call","status":"completed"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}],` + pgRespUsage + `}`

// pgRespStream is a complete passthrough stream; pgRespCutStream stops before its terminal event.
const pgRespStream = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"Hello"}

event: response.completed
data: {"type":"response.completed","response":` + pgRespObject + `}

`
const pgRespCutStream = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}

`

// pgResponsesUpstream answers the passthrough (3A) with body — a Responses object or
// an SSE stream — and chat (3B) like pgCacheChatProvider (its stream also writes 200 cache tokens).
// got is the request body it was last handed on the passthrough.
type pgResponsesUpstream struct {
	pgCacheChatProvider
	body string
	got  []byte
}

func (p *pgResponsesUpstream) Responses(_ context.Context, req []byte, _ string) (io.ReadCloser, int, error) {
	p.got = req
	return io.NopCloser(strings.NewReader(p.body)), http.StatusOK, nil
}

// pgRespExtra marks the mapping as a passthrough route with every billing knob configured.
const pgRespExtra = `{"supports_responses":true,"cache_read_multiplier":0.5,` +
	`"service_tier_multipliers":{"priority":1.5},"tool_prices":{"web_search_call":10}}`

func newResponsesPlayground(t *testing.T, body, extra string) (*PlaygroundHandler, *gorm.DB) {
	t.Helper()
	return newResponsesPlaygroundWith(t, &pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}, body: body}, extra)
}

// newResponsesPlaygroundWith is newResponsesPlayground with the provider of the
// caller's choice.
func newResponsesPlaygroundWith(t *testing.T, up provider.Provider, extra string) (*PlaygroundHandler, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	reg := provider.NewRegistry()
	reg.Register("fake", up)
	resolver := router.NewResolver(reg, &pgCacheModelRepo{extra: extra}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)),
		nil, nil, nil, nil, nil), db
}

func responsesContext(t *testing.T, body string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/responses", strings.NewReader(body))
	c.Set("org_id", int64(7))
	return c, w
}

// pgRespRequest asks for the priority tier and a web search: a passthrough forwards
// both to the upstream (and bills them), a translation drops both.
const pgRespRequest = `{"model":"test-model","input":"hi","service_tier":"priority","tools":[{"type":"web_search_call"}]}`

// assertPricedLikeGateway checks the row and the budget context of a passthrough that ran with the
// full request: token cost × tier + the tool price, tier and tools on the row.
func assertPricedLikeGateway(t *testing.T, c *gin.Context, row model.UsageLog) {
	t.Helper()
	total := pgRespTokenCost*pgRespTierMult + pgRespToolPrice
	assert.InDelta(t, total, c.GetFloat64("cost"), 1e-12, "AdminReportBudgetUsage reads this")
	assert.Equal(t, 1000, row.InputTokens, "cache tokens stay part of the input")
	assert.Equal(t, 50, row.OutputTokens)
	assert.Equal(t, 600, row.CacheReadTokens)
	assert.Equal(t, 12, row.ReasoningTokens)
	assert.InDelta(t, total, row.Cost, 1e-12, "ledger row and budget charge are the same number")
	require.NotNil(t, row.CacheDiscount)
	assert.InDelta(t, pgRespDiscount*pgRespTierMult, *row.CacheDiscount, 1e-12, "the discount rides the tier")
	assert.Equal(t, "priority", row.ServiceTier)
	assert.Contains(t, string(row.ToolsUsed), `"requested":["web_search_call"]`)
	assert.Contains(t, string(row.ToolsUsed), `"executed":["web_search_call"]`)
	assert.Contains(t, string(row.ToolsUsed), `"tier_mult":1.5`)
	assert.Contains(t, string(row.ToolsUsed), `"tool_cost":10`)
}

func TestPlaygroundResponses_PassthroughNonStream_BillsLikeGateway(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlayground(t, pgRespObject, pgRespExtra)
	c, w := responsesContext(t, pgRespRequest)

	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"web_search_call"`, "the upstream body is delivered verbatim")
	assertPricedLikeGateway(t, c, waitForPlaygroundRow(t, db))
}

func TestPlaygroundResponses_PassthroughStream_BillsLikeGateway(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlayground(t, pgRespStream, pgRespExtra)
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true,"service_tier":"priority","tools":[{"type":"web_search_call"}]}`)

	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "event: response.completed", "the stream is relayed as is")
	assertPricedLikeGateway(t, c, waitForPlaygroundRow(t, db))
}

func TestPlaygroundResponses_PassthroughWithoutBillingKeys_IsPlainTokenCost(t *testing.T) {
	t.Parallel()
	// The mapping sets no tier multiplier and no tool price: both stay neutral.
	h, db := newResponsesPlayground(t, pgRespObject, `{"supports_responses":true,"cache_read_multiplier":0.5}`)
	c, w := responsesContext(t, pgRespRequest)

	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	row := waitForPlaygroundRow(t, db)
	assert.InDelta(t, pgRespTokenCost, c.GetFloat64("cost"), 1e-12)
	assert.InDelta(t, pgRespTokenCost, row.Cost, 1e-12)
	assert.Equal(t, "priority", row.ServiceTier, "the tier is recorded even when it has no multiplier")
	assert.Contains(t, string(row.ToolsUsed), `"tool_cost":0`)
}

func TestPlaygroundResponses_TranslatedNonStream_RecordsTokensWithoutTierOrTools(t *testing.T) {
	t.Parallel()
	// No supports_responses flag: the route translates to chat/completions, which never
	// saw the tier or the tools — nothing is billed for them (the gateway's rule).
	h, db := newResponsesPlayground(t, "", `{"service_tier_multipliers":{"priority":1.5},"tool_prices":{"web_search_call":10},"cache_read_multiplier":0.5}`)
	c, w := responsesContext(t, pgRespRequest)

	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	row := waitForPlaygroundRow(t, db)
	assert.InDelta(t, pgRespTokenCost, c.GetFloat64("cost"), 1e-12)
	assert.Equal(t, 1000, row.InputTokens)
	assert.Equal(t, 50, row.OutputTokens)
	assert.Equal(t, 600, row.CacheReadTokens, "the translated object carries the chat usage's cached tokens")
	assert.InDelta(t, pgRespTokenCost, row.Cost, 1e-12)
	require.NotNil(t, row.CacheDiscount)
	assert.InDelta(t, pgRespDiscount, *row.CacheDiscount, 1e-12)
	assert.Empty(t, row.ServiceTier)
	assert.NotContains(t, string(row.ToolsUsed), "web_search_call")
}

func TestPlaygroundResponses_TranslatedStream_RecordsCacheReadAndWrite(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlayground(t, "", `{"cache_read_multiplier":0.5}`)
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)

	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	// Cache writes are part of the input too: at the default 1x they add nothing on top.
	assert.InDelta(t, pgRespTokenCost, c.GetFloat64("cost"), 1e-12)
	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 600, row.CacheReadTokens)
	assert.Equal(t, 200, row.CacheCreationTokens, "the write side rides the stream usage chunk too")
	assert.InDelta(t, pgRespTokenCost, row.Cost, 1e-12)
	require.NotNil(t, row.CacheDiscount)
	assert.InDelta(t, pgRespDiscount, *row.CacheDiscount, 1e-12)
}

// A stream cut before its terminal event reports no usage — the usage rides
// the terminal event. The turn is estimated, as the gateway's /v1/responses
// estimates a turn it has no usage for: the row carries the estimate, says so,
// and says how the stream ended.
func TestPlaygroundResponses_StreamCutBeforeCompletion_RecordsAnEstimate(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlayground(t, pgRespCutStream, pgRespExtra)
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true,"service_tier":"priority"}`)

	h.Responses(c)

	assert.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "upstream stream ended before completion")
	_, hasCost := c.Get("cost")
	assert.True(t, hasCost, "the turn is booked on the estimate")
	row := waitForPlaygroundRow(t, db)
	assert.True(t, row.TokensEstimated, "the row says its tokens are the gateway's estimate")
	assert.Equal(t, 1, row.InputTokens, "the input, as asked")
	assert.Equal(t, 0, row.OutputTokens, "the cut stream carried no text")
	assert.Equal(t, model.StreamEndInterrupted, row.StreamEnd)
}

func TestPGResponsesUsageFromPayload(t *testing.T) {
	t.Parallel()
	// Non-stream result body.
	u, ok := pgResponsesUsageFromPayload([]byte(pgRespObject))
	require.True(t, ok)
	assert.True(t, u.measured)
	assert.Equal(t, 1000, u.inputTokens)
	assert.Equal(t, 50, u.outputTokens)
	assert.Equal(t, 600, u.cacheRead)
	assert.Equal(t, 0, u.cacheCreation, "Responses reports no cache-write counter")
	assert.Equal(t, 12, u.reasoningTokens)
	assert.Equal(t, []string{"web_search_call"}, u.billing.Executed, "reasoning and message items are not tools")

	// response.completed event: the object nests under "response".
	u, ok = pgResponsesUsageFromPayload([]byte(`{"type":"response.completed","response":` + pgRespObject + `}`))
	require.True(t, ok)
	assert.Equal(t, 1000, u.inputTokens)
	assert.Equal(t, 600, u.cacheRead)
	assert.Equal(t, []string{"web_search_call"}, u.billing.Executed)

	// No usage block, an unparsable payload, nothing at all.
	for _, payload := range []string{`{"type":"response.created","response":{"id":"resp_1"}}`, `{"id":"resp_1","output":[]}`, `{broken`, ``} {
		_, ok = pgResponsesUsageFromPayload([]byte(payload))
		assert.False(t, ok, payload)
	}
}
