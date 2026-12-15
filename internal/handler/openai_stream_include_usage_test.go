package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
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

// The gateway asks the upstream for usage on every stream — billing settles on
// it — whatever the client asked for. The client's include_usage decides only
// what it is sent: a usage-only chunk reaches it when it asked for one. A
// client that said false used to leave the gateway with nothing but an
// estimate to bill on.

// captureStreamProvider records the stream options the gateway sent upstream.
type captureStreamProvider struct {
	got    *domain.StreamOptions
	frames []domain.SSEChunk
}

func (p *captureStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}

func (p *captureStreamProvider) StreamChat(_ context.Context, req *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	if req.StreamOptions != nil {
		so := *req.StreamOptions
		p.got = &so
	}
	ch := make(chan domain.SSEChunk, len(p.frames)+1)
	for _, f := range p.frames {
		ch <- f
	}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func (p *captureStreamProvider) Name() string { return "capture" }

func runStreamWithClientUsageChoice(t *testing.T, streamOptions *domain.StreamOptions) (string, *domain.StreamOptions, model.UsageLog) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	p := &captureStreamProvider{frames: []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{Content: "hi"}, ""),
		deltaChunk(domain.OpenAIChunkDelta{}, "stop"),
		// What an upstream sends once it was asked: a usage-only trailing chunk.
		{Chunk: &domain.OpenAIChunk{Model: "m", Choices: []domain.OpenAIChunkChoice{}, Usage: &domain.OpenAIChunkUsage{
			PromptTokens: 100, CompletionTokens: 5, TotalTokens: 105,
			PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 60},
		}}},
	}}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{}}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, StreamOptions: streamOptions, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "usage-test")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond, "usage row must be written")
	require.Len(t, rows, 1)
	return w.Body.String(), p.got, rows[0]
}

func TestOpenAIStream_UsageIsRequestedUpstreamWhateverTheClientAsked(t *testing.T) {
	t.Parallel()

	settled := func(t *testing.T, row model.UsageLog) {
		t.Helper()
		assert.Equal(t, 100, row.InputTokens, "the upstream's prompt_tokens, not an estimate")
		assert.Equal(t, 5, row.OutputTokens)
		assert.Equal(t, 60, row.CacheReadTokens, "cached_tokens settles from the upstream's usage")
	}

	// include_usage:false — the gateway still asks, still settles on the real
	// counts, and sends the client no usage chunk.
	body, asked, row := runStreamWithClientUsageChoice(t, &domain.StreamOptions{IncludeUsage: false})
	require.NotNil(t, asked, "the gateway must tell the upstream what it wants")
	assert.True(t, asked.IncludeUsage)
	settled(t, row)
	assert.NotContains(t, body, `"prompt_tokens"`, "the client asked for no usage chunk: body=%s", body)
	assert.Equal(t, 1, strings.Count(body, "data: [DONE]"))

	// include_usage:true — the usage chunk is sent.
	body, asked, row = runStreamWithClientUsageChoice(t, &domain.StreamOptions{IncludeUsage: true})
	require.NotNil(t, asked)
	assert.True(t, asked.IncludeUsage)
	settled(t, row)
	assert.Contains(t, body, `"prompt_tokens":100`, "body=%s", body)

	// No stream_options — asked upstream, and the chunk is still sent, as it
	// always has been.
	body, asked, row = runStreamWithClientUsageChoice(t, nil)
	require.NotNil(t, asked)
	assert.True(t, asked.IncludeUsage)
	settled(t, row)
	assert.Contains(t, body, `"prompt_tokens":100`, "body=%s", body)
}

func TestOpenAIStream_SuppressedUsageChunkStillCountsReasoning(t *testing.T) {
	t.Parallel()

	// The suppressed frame is consumed for accounting before it is dropped.
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	p := &captureStreamProvider{frames: []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{Content: "hi"}, ""),
		deltaChunk(domain.OpenAIChunkDelta{}, "stop"),
		{Chunk: &domain.OpenAIChunk{Model: "m", Choices: []domain.OpenAIChunkChoice{}, Usage: &domain.OpenAIChunkUsage{
			PromptTokens: 10, CompletionTokens: 50, TotalTokens: 60,
			CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 20},
		}}},
	}}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{}}}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, StreamOptions: &domain.StreamOptions{IncludeUsage: false},
		Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "usage-test")
	require.Equal(t, http.StatusOK, w.Code)

	ot, ok := c.Get("output_tokens")
	require.True(t, ok)
	assert.Equal(t, 50, ot.(int), "the suppressed frame's completion_tokens is what the stream settles on")
	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, 20, rows[0].ReasoningTokens)
}
