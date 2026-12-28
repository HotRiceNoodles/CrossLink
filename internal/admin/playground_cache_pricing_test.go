package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The playground prices prompt-cache tokens exactly like /v1/chat/completions: cache
// tokens at the input price unless the mapping sets cache_read_multiplier /
// cache_write_multiplier. Its rows used to carry neither the cache tokens nor the
// priced cost, and the org budget was charged list price for both paths.

// pgCacheChatProvider answers chat and stream with usage carrying prompt-cache tokens:
// 1000 in / 50 out, 600 of the input read from the cache, 200 written (stream only).
type pgCacheChatProvider struct{ pgStreamProvider }

func (p *pgCacheChatProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage: domain.OpenAIUsage{PromptTokens: 1000, CompletionTokens: 50, TotalTokens: 1050,
			PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 600}},
	}, nil
}

func (p *pgCacheChatProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{
		Delta: domain.OpenAIChunkDelta{Content: "hello"},
	}}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{
		PromptTokens: 1000, CompletionTokens: 50,
		PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 600},
		CacheCreationTokens: 200,
	}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// pgCacheModelRepo serves one mapping at 0.01 in / 0.03 out per 1K with the given
// extra_config.
type pgCacheModelRepo struct{ extra string }

func (m *pgCacheModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "test-model" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 1, ModelName: name, ProviderModel: "fake-model", Weight: 100, Priority: 1, Status: 1,
		InputPrice: 0.01, OutputPrice: 0.03, ExtraConfig: datatypes.JSON(m.extra),
		Provider: model.Provider{Name: "fake", Status: 1},
	}}, nil
}

func newCachePricedPlayground(t *testing.T, extra string) (*PlaygroundHandler, *gorm.DB) {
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
	reg.Register("fake", &pgCacheChatProvider{pgStreamProvider{name: "fake"}})
	resolver := router.NewResolver(reg, &pgCacheModelRepo{extra: extra}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)),
		nil, nil, nil, nil, nil), db
}

func playgroundContext(t *testing.T, stream bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	path := "/admin/api/playground/chat"
	if stream {
		path = "/admin/api/playground/stream"
	}
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(
		`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
	c.Set("org_id", int64(7))
	return c, w
}

func waitForPlaygroundRow(t *testing.T, db *gorm.DB) model.UsageLog {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var logs []model.UsageLog
		require.NoError(t, db.Where("route_type = ?", "playground").Find(&logs).Error)
		if len(logs) == 1 {
			return logs[0]
		}
		require.LessOrEqual(t, len(logs), 1, "exactly one playground row expected")
		if time.Now().After(deadline) {
			t.Fatal("playground request was not recorded in usage_logs")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// List price: 0.01*1000/1000 + 0.03*50/1000. Read 0.5x: -0.01*600*0.5/1000.
const (
	pgCacheListCost   = 0.0115
	pgCachePricedCost = 0.0085
	pgCacheDiscount   = 0.003
)

func TestPlayground_Chat_RecordsCacheTokensAndPricedCost(t *testing.T) {
	t.Parallel()
	h, db := newCachePricedPlayground(t, `{"cache_read_multiplier":0.5}`)
	c, w := playgroundContext(t, false)

	h.Chat(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.InDelta(t, pgCachePricedCost, c.GetFloat64("cost"), 1e-12,
		"AdminReportBudgetUsage reads this; it used to fall back to tokens x list price")

	// The client sees the same cache counters the row is settled on.
	var resp struct {
		Data struct {
			Tokens pgClientUsage `json:"tokens"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), "body=%s", w.Body.String())
	assert.Equal(t, 1000, resp.Data.Tokens.Input)
	assert.Equal(t, 50, resp.Data.Tokens.Output)
	assert.Equal(t, 600, resp.Data.Tokens.CacheReadTokens, "non-stream: cache counters ride the tokens block")
	assert.Equal(t, 0, resp.Data.Tokens.CacheCreationTokens)

	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 600, row.CacheReadTokens)
	assert.Equal(t, 0, row.CacheCreationTokens)
	assert.Equal(t, 1000, row.InputTokens, "cache tokens stay part of the input")
	assert.InDelta(t, pgCachePricedCost, row.Cost, 1e-12, "ledger row and budget charge are the same number")
	require.NotNil(t, row.CacheDiscount)
	assert.InDelta(t, pgCacheDiscount, *row.CacheDiscount, 1e-12)
}

func TestPlayground_StreamChat_RecordsCacheTokensAndPricedCost(t *testing.T) {
	t.Parallel()
	h, db := newCachePricedPlayground(t, `{"cache_read_multiplier":0.5}`)
	c, w := playgroundContext(t, true)

	h.StreamChat(c)

	assert.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.InDelta(t, pgCachePricedCost, c.GetFloat64("cost"), 1e-12)

	// The gateway usage event (the last data: line before the final [DONE])
	// carries the cache counters the row is settled on.
	usageEv := playgroundUsageEvent(t, w.Body.String())
	assert.Equal(t, 1000, usageEv.Input)
	assert.Equal(t, 50, usageEv.Output)
	assert.Equal(t, 600, usageEv.CacheReadTokens, "stream: cache counters ride the gateway usage event")
	assert.Equal(t, 200, usageEv.CacheCreationTokens)

	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 600, row.CacheReadTokens)
	assert.Equal(t, 200, row.CacheCreationTokens, "the write side rides the stream usage chunk too")
	assert.InDelta(t, pgCachePricedCost, row.Cost, 1e-12)
	require.NotNil(t, row.CacheDiscount)
	assert.InDelta(t, pgCacheDiscount, *row.CacheDiscount, 1e-12)
}

// playgroundUsageEvent decodes the gateway's own {"type":"usage"} event from a
// playground SSE body (what the console reads for latency / provider / tokens).
type pgClientUsage struct {
	Input               int   `json:"input"`
	Output              int   `json:"output"`
	CacheReadTokens     int   `json:"cache_read_tokens"`
	CacheCreationTokens int   `json:"cache_creation_tokens"`
	ReasoningTokens     int   `json:"reasoning_tokens"`
	LatencyMs           int64 `json:"latency_ms"`
	// FirstTokenMs is the time to the model's first output; null when none arrived.
	FirstTokenMs *int `json:"first_token_ms"`
}

func playgroundUsageEvent(t *testing.T, sseBody string) pgClientUsage {
	t.Helper()
	for _, line := range strings.Split(sseBody, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		// The event is a Go map, so key order is sorted ("data" before "type"): match on the decoded type.
		var ev struct {
			Type string        `json:"type"`
			Data pgClientUsage `json:"data"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil || ev.Type != "usage" {
			continue
		}
		return ev.Data
	}
	t.Fatalf("no gateway usage event in stream body:\n%s", sseBody)
	return pgClientUsage{}
}

// Without a multiplier the playground default is the /v1/chat/completions one: cache
// tokens at the input price, a recorded discount of exactly 0 (not NULL).
func TestPlayground_Chat_DefaultPricesCacheTokensAtInputPrice(t *testing.T) {
	t.Parallel()
	h, db := newCachePricedPlayground(t, "")
	c, _ := playgroundContext(t, false)

	h.Chat(c)

	assert.InDelta(t, pgCacheListCost, c.GetFloat64("cost"), 1e-12)
	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 600, row.CacheReadTokens)
	assert.InDelta(t, pgCacheListCost, row.Cost, 1e-12)
	require.NotNil(t, row.CacheDiscount, "a priced row records its discount")
	assert.Zero(t, *row.CacheDiscount)
}
