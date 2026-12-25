package handler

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
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// /v1/chat/completions streaming settles on the gateway's usage convention:
//   - usage frames are cumulative but may be SPLIT across chunks (prompt and
//     cache counts on an early frame, completion and reasoning on a trailing
//     one after finish_reason); every field must survive the merge;
//   - reasoning and tool-call deltas are output tokens: they count toward the
//     estimate used when the upstream reported no usage, and toward first-token
//     latency.

type framesStreamProvider struct {
	frames []domain.SSEChunk
	// firstDelay stands in for the upstream's time-to-first-byte, so the
	// recorded first-token latency is distinguishable from "never set".
	firstDelay time.Duration
	// cut closes the upstream channel without a [DONE] marker — the stream was
	// truncated, not finished.
	cut bool
}

func (p *framesStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}

func (p *framesStreamProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	time.Sleep(p.firstDelay)
	ch := make(chan domain.SSEChunk, len(p.frames)+1)
	for _, f := range p.frames {
		ch <- f
	}
	if !p.cut {
		ch <- domain.SSEChunk{Done: true}
	}
	close(ch)
	return ch, nil
}

func (p *framesStreamProvider) Name() string { return "frames" }

func runFramesStream(t *testing.T, frames []domain.SSEChunk) (string, model.UsageLog) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	// The usage row is written by a background goroutine; :memory: is private
	// per connection, so pin one connection (openai_stream_cache_test precedent).
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{Provider: &framesStreamProvider{frames: frames, firstDelay: 15 * time.Millisecond},
		ProviderModel: "synthetic", ProviderRow: &model.Provider{}}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Accept", "text/event-stream")
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "usage-test")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond, "usage row must be written")
	require.Len(t, rows, 1, "exactly one usage row per request")
	return w.Body.String(), rows[0]
}

func deltaChunk(delta domain.OpenAIChunkDelta, finish string) domain.SSEChunk {
	choice := domain.OpenAIChunkChoice{Delta: delta}
	if finish != "" {
		choice.FinishReason = &finish
	}
	return domain.SSEChunk{Chunk: &domain.OpenAIChunk{Model: "m", Choices: []domain.OpenAIChunkChoice{choice}}}
}

func toolCallChunk(name, args string) domain.SSEChunk {
	return deltaChunk(domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{
		Index: 0, ID: "call_1", Function: domain.OpenAIChunkFunctionCall{Name: name, Arguments: args}}}}, "")
}

func TestOpenAIStream_SplitUsageFramesSettleMerged(t *testing.T) {
	t.Parallel()

	frames := []domain.SSEChunk{
		// Early frame: prompt + prompt-cache counts ride the first delta.
		{Chunk: &domain.OpenAIChunk{Model: "m", Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{ReasoningContent: "Let me think"}}},
			Usage: &domain.OpenAIChunkUsage{PromptTokens: 1000, TotalTokens: 1000,
				PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 600}}}},
		toolCallChunk("get_weather", `{"city":"Osaka"}`),
		deltaChunk(domain.OpenAIChunkDelta{}, "tool_calls"),
		// Trailing frame after finish_reason: completion-only (no prompt counts).
		{Chunk: &domain.OpenAIChunk{Model: "m", Choices: []domain.OpenAIChunkChoice{},
			Usage: &domain.OpenAIChunkUsage{CompletionTokens: 50,
				CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 20}}}},
	}

	body, row := runFramesStream(t, frames)

	assert.NotContains(t, body, "stream_interrupted")
	assert.Equal(t, 1, strings.Count(body, "data: [DONE]"))

	// The trailing completion-only frame must not erase the prompt / cache counts.
	assert.Equal(t, 1000, row.InputTokens, "prompt_tokens (incl. cache) from the early usage frame")
	assert.Equal(t, 50, row.OutputTokens)
	assert.Equal(t, 600, row.CacheReadTokens, "cached_tokens is a subset of input and must survive the merge")
	assert.Equal(t, 0, row.CacheCreationTokens)
	assert.Equal(t, 20, row.ReasoningTokens, "reasoning_tokens is a subset of output, recorded separately")
	// First delta was reasoning-only: it still starts the clock (the upstream
	// held its first frame for 15ms).
	require.NotNil(t, row.FirstTokenMs, "a reasoning-only first delta counts as first token")
	assert.GreaterOrEqual(t, *row.FirstTokenMs, 10)
}

func TestOpenAIStream_NoUsage_EstimateCountsReasoningAndToolCalls(t *testing.T) {
	t.Parallel()

	reasoning, toolName, toolArgs := "Let me think about it", "get_weather", `{"city":"Osaka"}`
	frames := []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{ReasoningContent: reasoning}, ""),
		toolCallChunk(toolName, toolArgs),
		deltaChunk(domain.OpenAIChunkDelta{}, "tool_calls"),
	}

	_, row := runFramesStream(t, frames)

	// One estimate over everything the stream carried, not one per piece.
	want := token.Estimate(reasoning + toolName + toolArgs)
	assert.Equal(t, want, row.OutputTokens, "the estimate covers reasoning and tool-call name/arguments, nothing else")
	assert.Greater(t, row.OutputTokens, 0)
	assert.Zero(t, row.ReasoningTokens, "no usage frame: nothing is known about the reasoning subset")
	assert.Equal(t, 0, row.CacheReadTokens)
	// The only deltas were reasoning and a tool call, yet the clock started.
	require.NotNil(t, row.FirstTokenMs, "a tool-call / reasoning-only stream still has a first token")
}

func TestOpenAIStream_ZeroUsageInputEstimateIncludesReasoningAndToolName(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{
		Provider:      &framesStreamProvider{frames: []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: "done"}, "stop")}},
		ProviderModel: "synthetic", ProviderRow: &model.Provider{},
	}}

	msgs := []domain.OpenAIMessage{
		{
			Role:             "assistant",
			Content:          "Checking now.",
			ReasoningContent: "Let me carefully analyze every constraint before choosing which tool to invoke.",
			ToolCalls: []domain.OpenAIToolCall{{
				ID:   "call_1",
				Type: "function",
				Function: domain.OpenAIFunctionCall{
					Name:      "search_enterprise_knowledge_base",
					Arguments: `{"q":"cache"}`,
				},
			}},
		},
		{Role: "user", Content: "continue"},
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Accept", "text/event-stream")
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, Model: "synthetic", Messages: msgs}, nil, 0, time.Now(), "est-test")
	require.Equal(t, http.StatusOK, w.Code)

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	require.Len(t, rows, 1)

	want := estimateOpenAIInputTokens(&domain.OpenAIRequest{Messages: msgs})
	withoutExtras := token.Estimate("Checking now.") + token.Estimate(`{"q":"cache"}`) + token.Estimate("continue")
	assert.Equal(t, want, rows[0].InputTokens)
	assert.Greater(t, rows[0].InputTokens, withoutExtras, "fallback estimate must count ReasoningContent and ToolCall Function.Name")
}

type ttlNonStreamProvider struct{}

func (p *ttlNonStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage: domain.OpenAIUsage{
			PromptTokens:           1000,
			CompletionTokens:       100,
			TotalTokens:            1100,
			PromptTokensDetails:    &domain.PromptTokensDetails{CachedTokens: 400},
			CacheCreationTokens:    300,
			AnthropicCacheCreation: &domain.AnthropicCacheCreation{Ephemeral5mInputTokens: 200, Ephemeral1hInputTokens: 100},
		},
	}, nil
}

func (p *ttlNonStreamProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "ok"}}}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{
		PromptTokens:           1000,
		CompletionTokens:       100,
		TotalTokens:            1100,
		PromptTokensDetails:    &domain.PromptTokensDetails{CachedTokens: 400},
		CacheCreationTokens:    300,
		AnthropicCacheCreation: &domain.AnthropicCacheCreation{Ephemeral5mInputTokens: 200, Ephemeral1hInputTokens: 100},
	}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func (p *ttlNonStreamProvider) Name() string { return "ttl-openai" }

func TestOpenAI_OneHourCacheWritePricedWithTTL(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	extra := json.RawMessage(`{"cache_read_multiplier":0.1,"cache_write_multiplier":1.25,"cache_write_1h_multiplier":2.0}`)
	// full=0.013, read=-0.0036, 5m=+0.0005, 1h=+0.001 => cost=0.0109, discount=0.0021
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			db := cachePricingDB(t)
			h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
			routes := []*router.RouteResult{{
				Provider: &ttlNonStreamProvider{}, ProviderModel: "claude", ProviderRow: &model.Provider{},
				InputPrice: 0.01, OutputPrice: 0.03, ExtraConfig: extra,
			}}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req := &domain.OpenAIRequest{Stream: stream, Model: "claude", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
			if stream {
				c.Request.Header.Set("Accept", "text/event-stream")
				h.handleStream(c, routes, req, nil, 0, time.Now(), "")
			} else {
				h.handleNonStream(c, routes, req, nil, 0, time.Now(), "")
			}
			require.Equal(t, http.StatusOK, w.Code)
			assert.InDelta(t, 0.0109, c.GetFloat64("cost"), 1e-12)

			var rows []model.UsageLog
			require.Eventually(t, func() bool {
				db.Order("id").Find(&rows)
				return len(rows) >= 1
			}, 2*time.Second, 10*time.Millisecond)
			require.Len(t, rows, 1)
			assert.InDelta(t, 0.0109, rows[0].Cost, 1e-12)
			assert.Equal(t, 100, rows[0].CacheCreation1hTokens)
			require.NotNil(t, rows[0].CacheDiscount)
			assert.InDelta(t, 0.0021, *rows[0].CacheDiscount, 1e-12)
		})
	}
}
