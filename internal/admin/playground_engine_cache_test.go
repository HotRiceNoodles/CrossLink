package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Playground rows record what the engine's KV prefix cache wrote (vLLM
// created_cache_tokens) the way the gateway's rows do, and the count takes no
// price.

// pgEngineCacheProvider answers like the reasoning provider (100 in / 50 out,
// 60 read from the prompt cache) and adds a cache-write count of 696. On the
// stream the count arrives in the trailing frame, apart from the read count.
type pgEngineCacheProvider struct{ pgStreamProvider }

func (p *pgEngineCacheProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage: domain.OpenAIUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150,
			PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 60, CreatedCacheTokens: 696}},
	}, nil
}

func (p *pgEngineCacheProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{
		Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "hel"}}},
		Usage:   &domain.OpenAIChunkUsage{PromptTokens: 100, PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 60}},
	}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{
		Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "lo"}}},
		Usage:   &domain.OpenAIChunkUsage{CompletionTokens: 50, PromptTokensDetails: &domain.PromptTokensDetails{CreatedCacheTokens: 696}},
	}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func TestPlayground_Chat_RecordsEngineCacheCreatedTokens(t *testing.T) {
	t.Parallel()

	db, c, w := runPlaygroundChatWith(t, false, &pgEngineCacheProvider{pgStreamProvider{name: "fake"}})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 696, row.EngineCacheCreatedTokens, "recorded")
	assert.Equal(t, 60, row.CacheReadTokens)
	assert.Equal(t, 0, row.CacheCreationTokens, "not the priced Anthropic cache write")
	assert.InDelta(t, pgReasoningCost, row.Cost, 1e-12, "the write count takes no price")
	assert.InDelta(t, pgReasoningCost, c.GetFloat64("cost"), 1e-12)
}

func TestPlayground_StreamChat_KeepsEngineCacheCreatedTokensFromATrailingFrame(t *testing.T) {
	t.Parallel()

	db, _, w := runPlaygroundChatWith(t, true, &pgEngineCacheProvider{pgStreamProvider{name: "fake"}})
	require.Equal(t, http.StatusOK, w.Code)

	// The count came in a frame of its own: merging the frames kept it, and
	// did not let that frame erase the read count of the earlier one.
	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, 696, row.EngineCacheCreatedTokens)
	assert.Equal(t, 60, row.CacheReadTokens)
	assert.InDelta(t, pgReasoningCost, row.Cost, 1e-12)
}
