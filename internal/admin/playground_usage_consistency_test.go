package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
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

// Playground chat settles on the same usage convention as /v1/chat/completions:
// reasoning_tokens is a subset of output (recorded, never added on top), and
// usage frames split across chunks are merged field-wise.

// pgReasoningProvider answers with 100 in / 50 out, 20 of the output being
// reasoning, 60 of the input read from the prompt cache.
type pgReasoningProvider struct{ pgStreamProvider }

func (p *pgReasoningProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage: domain.OpenAIUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150,
			PromptTokensDetails:     &domain.PromptTokensDetails{CachedTokens: 60},
			CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 20}},
	}, nil
}

func (p *pgReasoningProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	// Early frame: content + the prompt side of the usage.
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{
		Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "hel"}}},
		Usage:   &domain.OpenAIChunkUsage{PromptTokens: 100, PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 60}},
	}}
	// Trailing frame after finish_reason: the completion side only.
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{
		Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "lo"}}},
		Usage:   &domain.OpenAIChunkUsage{CompletionTokens: 50, CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 20}},
	}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// runReasoningPlayground drives one playground chat (stream or not) through
// pgReasoningProvider on the cache-priced mapping of the cache-pricing tests
// (0.01 in / 0.03 out per 1K, cache reads at 0.5x).
func runReasoningPlayground(t *testing.T, stream bool) (*gorm.DB, *gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	return runPlaygroundChatWith(t, stream, &pgReasoningProvider{pgStreamProvider{name: "fake"}})
}

// runPlaygroundChatWith is runReasoningPlayground with the provider of the
// caller's choice, on the same mapping.
func runPlaygroundChatWith(t *testing.T, stream bool, p provider.Provider) (*gorm.DB, *gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	// :memory: is per connection; pin one or the async logUsage INSERT lands elsewhere.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	reg := provider.NewRegistry()
	reg.Register("fake", p)
	resolver := router.NewResolver(reg, &pgCacheModelRepo{extra: `{"cache_read_multiplier":0.5}`}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)),
		nil, nil, nil, nil, nil)

	c, w := playgroundContext(t, stream)
	if stream {
		h.StreamChat(c)
	} else {
		h.Chat(c)
	}
	return db, c, w
}

// 0.01*100/1000 + 0.03*50/1000 - 0.01*60*0.5/1000: reasoning is priced inside
// the output count, never twice.
const pgReasoningCost = 0.0022

func TestPlayground_Chat_RecordsReasoningAsSubsetOfOutput(t *testing.T) {
	t.Parallel()

	db, c, w := runReasoningPlayground(t, false)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data struct {
			Tokens pgClientUsage `json:"tokens"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), "body=%s", w.Body.String())
	assert.Equal(t, 100, resp.Data.Tokens.Input)
	assert.Equal(t, 50, resp.Data.Tokens.Output, "output already contains reasoning; it is not added on top")
	assert.Equal(t, 60, resp.Data.Tokens.CacheReadTokens)
	assert.Equal(t, 20, resp.Data.Tokens.ReasoningTokens)

	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 100, row.InputTokens)
	assert.Equal(t, 50, row.OutputTokens)
	assert.Equal(t, 20, row.ReasoningTokens, "reasoning subset is recorded for observability")
	assert.Equal(t, 60, row.CacheReadTokens, "cache reads stay a subset of input")
	assert.InDelta(t, pgReasoningCost, row.Cost, 1e-12)
	assert.InDelta(t, pgReasoningCost, c.GetFloat64("cost"), 1e-12, "ledger row and budget charge are the same number")
}

func TestPlayground_StreamChat_MergesSplitUsageFrames(t *testing.T) {
	t.Parallel()

	db, c, w := runReasoningPlayground(t, true)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), "stream_interrupted")
	assert.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"), "a completed stream ends with exactly one [DONE]")

	usageEv := playgroundUsageEvent(t, w.Body.String())
	assert.Equal(t, 100, usageEv.Input)
	assert.Equal(t, 50, usageEv.Output)
	assert.Equal(t, 60, usageEv.CacheReadTokens)
	assert.Equal(t, 20, usageEv.ReasoningTokens)

	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 100, row.InputTokens, "the trailing completion-only frame must not erase the prompt count")
	assert.Equal(t, 50, row.OutputTokens)
	assert.Equal(t, 20, row.ReasoningTokens)
	assert.Equal(t, 60, row.CacheReadTokens, "the trailing completion-only frame must not erase the cache count")
	assert.InDelta(t, pgReasoningCost, row.Cost, 1e-12)
	assert.InDelta(t, pgReasoningCost, c.GetFloat64("cost"), 1e-12, "ledger row and budget charge are the same number")
}

func TestPlayground_OneHourCacheWritePricedWithTTL(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	extra := json.RawMessage(`{"cache_read_multiplier":0.1,"cache_write_multiplier":1.25,"cache_write_1h_multiplier":2.0}`)
	route := &router.RouteResult{InputPrice: 0.01, OutputPrice: 0.03, ExtraConfig: extra}

	// Chat path helper: 1000 in (400 read, 300 write of which 100 is 1h), 100 out => 0.0109.
	cc := playgroundCacheCostWithTTL(route, 1000, 100, 400, 300, 100)
	assert.InDelta(t, 0.0109, cc.Cost, 1e-12)
	assert.InDelta(t, 0.0021, cc.Discount, 1e-12)

	// Responses 3B non-stream translated struct carries CacheCreation1hTokens.
	uTranslated := pgResponsesUsageFromTranslated(&domain.ResponsesResponse{
		Usage: domain.ResponsesUsage{
			InputTokens:           1000,
			OutputTokens:          100,
			TotalTokens:           1100,
			CacheCreationTokens:   300,
			CacheCreation1hTokens: 100,
			InputTokensDetails:    &domain.ResponsesInputTokensDetails{CachedTokens: 400},
		},
	}, nil)
	c1, _ := gin.CreateTestContext(httptest.NewRecorder())
	cost1, extra1 := priceResponsesUsage(c1, nil, route, uTranslated)
	require.NotNil(t, cost1)
	require.NotNil(t, extra1)
	assert.Equal(t, 100, extra1.CacheCreation1hTokens)
	assert.InDelta(t, 0.0109, cost1.Cost, 1e-12)
	assert.InDelta(t, 0.0109, c1.GetFloat64("cost"), 1e-12)

	// Responses 3B stream chunk usage carries AnthropicCacheCreation.Ephemeral1hInputTokens.
	uStream := pgResponsesUsageFromChunkUsage(&domain.OpenAIChunkUsage{
		PromptTokens:           1000,
		CompletionTokens:       100,
		PromptTokensDetails:    &domain.PromptTokensDetails{CachedTokens: 400},
		CacheCreationTokens:    300,
		AnthropicCacheCreation: &domain.AnthropicCacheCreation{Ephemeral5mInputTokens: 200, Ephemeral1hInputTokens: 100},
	})
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	cost2, extra2 := priceResponsesUsage(c2, nil, route, uStream)
	require.NotNil(t, cost2)
	require.NotNil(t, extra2)
	assert.Equal(t, 100, extra2.CacheCreation1hTokens)
	assert.InDelta(t, 0.0109, cost2.Cost, 1e-12)
	assert.InDelta(t, 0.0109, c2.GetFloat64("cost"), 1e-12)

	// Tier-scaled passthrough: CacheCost.Full and CacheCost.Discount live in
	// the same tier-scaled space (Full == TokenCost*tierMult + Discount).
	tieredRoute := &router.RouteResult{
		Provider:   provider.NewOpenAICompatible("fake", "http://127.0.0.1", 0),
		InputPrice: 0.01, OutputPrice: 0.03,
		ExtraConfig: json.RawMessage(`{"supports_responses":true,"service_tier_multipliers":{"priority":1.5},"tool_prices":{"web_search_call":0.05},"cache_read_multiplier":0.1}`),
	}
	uTiered := pgResponsesUsage{
		measured:     true,
		inputTokens:  1000,
		outputTokens: 100,
		cacheRead:    400,
		billing:      service.ResponsesBilling{Executed: []string{"web_search_call"}},
	}
	c3, _ := gin.CreateTestContext(httptest.NewRecorder())
	cost3, _ := priceResponsesUsage(c3, []byte(`{"service_tier":"priority"}`), tieredRoute, uTiered)
	require.NotNil(t, cost3)
	// plain full = 0.013; tier-scaled full = 0.013 * 1.5 = 0.0195
	// cc.Cost = 0.013 - 0.0036 = 0.0094; tier-scaled token cost = 0.0141; discount = 0.0036 * 1.5 = 0.0054
	// TotalCost = 0.0141 + 0.05 = 0.0641
	assert.InDelta(t, 0.0195, cost3.Full, 1e-12)
	assert.InDelta(t, 0.0054, cost3.Discount, 1e-12)
	assert.InDelta(t, 0.0641, cost3.Cost, 1e-12)
}
