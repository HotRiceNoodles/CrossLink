package translator

import (
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
)

// TokensEstimated says whether a count the /v1/messages stream settles on is
// the gateway's estimate: both are when no usage frame came, the output alone
// when the frames reported the prompt but never a final completion count.
func TestStreamTranslator_TokensEstimated(t *testing.T) {
	t.Parallel()
	delta := domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "a whole sentence of output"}}}}}

	noUsage := NewStreamTranslator("msg_1", "m", 5)
	noUsage.TranslateChunk(delta)
	noUsage.TranslateChunk(domain.SSEChunk{Done: true})
	assert.True(t, noUsage.TokensEstimated(), "no usage frame: both counts are the gateway's")

	whole := NewStreamTranslator("msg_1", "m", 5)
	whole.TranslateChunk(delta)
	finish := domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{},
		Usage: &domain.OpenAIChunkUsage{PromptTokens: 9, CompletionTokens: 5}}}
	whole.TranslateChunk(finish)
	whole.TranslateChunk(domain.SSEChunk{Done: true})
	assert.False(t, whole.TokensEstimated(), "the final frame reported both counts")

	promptOnly := NewStreamTranslator("msg_1", "m", 5)
	promptOnly.TranslateChunk(delta)
	promptOnly.TranslateChunk(domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{},
		Usage: &domain.OpenAIChunkUsage{PromptTokens: 9}}})
	promptOnly.TranslateChunk(domain.SSEChunk{Done: true})
	assert.True(t, promptOnly.UsageSeen(), "the prompt count is the upstream's")
	assert.True(t, promptOnly.TokensEstimated(), "the output count is still the tally's")
}
