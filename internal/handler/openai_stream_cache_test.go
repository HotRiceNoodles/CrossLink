package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// KV-cache 命中观测修复(断点 B/E)的回归:
// 1. 流式 final usage chunk 的 PromptTokensDetails.cached_tokens 与
//    CacheCreationTokens 都必须落到 usage_logs(creation 此前被丢);
// 2. DeepSeek 方言 prompt_cache_hit_tokens 在 details 缺席时兜底。

type streamCacheCaptureProvider struct{}

func (p *streamCacheCaptureProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}
func (p *streamCacheCaptureProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 4)
	go func() {
		defer close(ch)
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "hi"}}}}}
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{
			PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150,
			PromptTokensDetails:     &domain.PromptTokensDetails{CachedTokens: 512},
			CacheCreationTokens:     128,
			CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 42},
		}}}
		ch <- domain.SSEChunk{Done: true}
	}()
	return ch, nil
}
func (p *streamCacheCaptureProvider) Name() string { return "stream-cache-cap" }

var _ provider.Provider = (*streamCacheCaptureProvider)(nil)

func TestOpenAIStream_UsageCacheColumnsPersisted(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	// The usage row is written by a BACKGROUND goroutine (submitUsageEntryFunc
	// → go fn()): with the default pool it may land on a second connection,
	// and :memory: is a PRIVATE db per connection — the row would be written
	// where the test's reads never see it. Single connection (retestSetup
	// precedent).
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	p := &streamCacheCaptureProvider{}
	routes := []*router.RouteResult{{Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{}}}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Accept", "text/event-stream")
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "cache-test")

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 2*time.Second, 10*time.Millisecond, "usage row must be written")
	require.Len(t, rows, 1)
	assert.Equal(t, 512, rows[0].CacheReadTokens, "cache_read_tokens from final usage chunk")
	assert.Equal(t, 128, rows[0].CacheCreationTokens, "断点 B: cache_creation_tokens must persist on the stream path")
	assert.Equal(t, 42, rows[0].ReasoningTokens)
}

func TestCacheReadTokensOf_DialectFallback(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 512, domain.CacheReadTokensOf(&domain.PromptTokensDetails{CachedTokens: 512}, 300), "standard field wins")
	assert.Equal(t, 300, domain.CacheReadTokensOf(nil, 300), "断点 E: DeepSeek prompt_cache_hit_tokens fallback")
	assert.Equal(t, 300, domain.CacheReadTokensOf(&domain.PromptTokensDetails{}, 300), "empty details falls back too")
	assert.Equal(t, 0, domain.CacheReadTokensOf(nil, 0))
}

// 断点 E wire 半边:openai_compatible 直接解码 usage,方言顶层字段必须进域模型。
func TestOpenAIUsage_ParsesDeepSeekDialectField(t *testing.T) {
	t.Parallel()
	var v struct {
		Usage domain.OpenAIUsage `json:"usage"`
	}
	body := `{"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_cache_hit_tokens":640,"prompt_cache_miss_tokens":360}}`
	require.NoError(t, json.Unmarshal([]byte(body), &v))
	assert.Equal(t, 640, v.Usage.PromptCacheHitTokens)
	assert.Equal(t, 640, domain.CacheReadTokensOf(v.Usage.PromptTokensDetails, v.Usage.PromptCacheHitTokens))
}
