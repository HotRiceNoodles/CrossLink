package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A trailing usage-only frame must not erase prompt/cache counts captured by
// an earlier frame, and every detail field must survive the merge.
func TestMergeChunkUsage_FieldWiseNoClobber(t *testing.T) {
	t.Parallel()
	first := &OpenAIChunkUsage{
		PromptTokens:           1800,
		PromptTokensDetails:    &PromptTokensDetails{CachedTokens: 600},
		CacheCreationTokens:    200,
		PromptCacheHitTokens:   0,
		AnthropicCacheCreation: &AnthropicCacheCreation{Ephemeral5mInputTokens: 200},
	}

	// Frame reporting ONLY completion tokens (PromptTokens == 0).
	second := &OpenAIChunkUsage{CompletionTokens: 42}

	// Frame with completion details and the DeepSeek dialect hit.
	third := &OpenAIChunkUsage{
		CompletionTokens:        42,
		CompletionTokensDetails: &CompletionTokensDetails{ReasoningTokens: 7},
		PromptCacheHitTokens:    35,
	}

	merged := MergeChunkUsage(first, second)
	merged = MergeChunkUsage(merged, third)

	assert.Equal(t, 1800, merged.PromptTokens)
	assert.Equal(t, 42, merged.CompletionTokens)
	assert.Equal(t, 1842, merged.TotalTokens)
	assert.Equal(t, 600, merged.CacheReadTokens(), "standard cached_tokens wins over the dialect field")
	assert.Equal(t, 35, merged.PromptCacheHitTokens, "dialect field is carried")
	assert.Equal(t, 200, merged.CacheCreationTokens)
	assert.Equal(t, 7, merged.CompletionTokensDetails.ReasoningTokens)
	require.NotNil(t, merged.AnthropicCacheCreation)
	assert.Equal(t, 200, merged.AnthropicCacheCreation.Ephemeral5mInputTokens)

	// Inputs are never mutated.
	assert.Equal(t, 0, first.CompletionTokens)
	assert.Nil(t, first.CompletionTokensDetails)

	// nil accumulates as identity.
	assert.Equal(t, second, MergeChunkUsage(nil, second))
	assert.Equal(t, second, MergeChunkUsage(second, nil))
	assert.Nil(t, MergeChunkUsage(nil, nil))
}

func TestChunkUsage_ToUsage_PromotesEveryField(t *testing.T) {
	t.Parallel()
	raw := `{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":600},` +
		`"completion_tokens_details":{"reasoning_tokens":8},"prompt_cache_hit_tokens":35}}`
	var chunk OpenAIChunk
	require.NoError(t, json.Unmarshal([]byte(raw), &chunk))
	require.NotNil(t, chunk.Usage, "the frame's usage block must decode")
	chunk.Usage.CacheCreationTokens = 200
	chunk.Usage.AnthropicCacheCreation = &AnthropicCacheCreation{Ephemeral1hInputTokens: 200}
	chunk.Usage.AnthropicIterations = []AnthropicUsageIteration{{Type: "compaction", InputTokens: 3, OutputTokens: 4}}

	u := chunk.Usage.ToUsage()
	assert.Equal(t, 1000, u.PromptTokens)
	assert.Equal(t, 50, u.CompletionTokens)
	assert.Equal(t, 1050, u.TotalTokens, "total is derived when the frame omits it")
	assert.Equal(t, 600, u.CacheReadTokens())
	assert.Equal(t, 35, u.PromptCacheHitTokens)
	assert.Equal(t, 200, u.CacheCreationTokens)
	assert.Equal(t, 8, u.CompletionTokensDetails.ReasoningTokens)
	assert.Equal(t, 200, u.AnthropicCacheCreation.Ephemeral1hInputTokens)
	assert.Len(t, u.AnthropicIterations, 1)

	// The promoted usage is the non-stream shape: cache read/write are subsets
	// of input, reasoning a subset of output — nothing is added on top.
	assert.Equal(t, u.PromptTokens+u.CompletionTokens, u.TotalTokens)

	var nilUsage *OpenAIChunkUsage
	assert.Equal(t, OpenAIUsage{}, nilUsage.ToUsage())
}

// The internal usage convention across all three protocols: cache read/write
// are SUBSETS of input, reasoning a SUBSET of output. The Anthropic split
// (input excludes cache) is the only exception and converts losslessly.
func TestUsageConvention_RoundTripTotalsAreStable(t *testing.T) {
	t.Parallel()
	anthropic := AnthropicUsage{InputTokens: 1000, OutputTokens: 50, CacheReadInputTokens: 600, CacheCreationInputTokens: 200}
	totalIn := anthropic.InputTokens + anthropic.CacheReadInputTokens + anthropic.CacheCreationInputTokens
	assert.Equal(t, 1800, totalIn)

	wire, err := json.Marshal(anthropic)
	require.NoError(t, err)
	var back AnthropicUsage
	require.NoError(t, json.Unmarshal(wire, &back))
	assert.Equal(t, totalIn, back.InputTokens+back.CacheReadInputTokens+back.CacheCreationInputTokens)
	assert.NotContains(t, string(wire), "iterations", "no iterations key without compaction")
	assert.NotContains(t, string(wire), "cache_creation\"", "no TTL split key when the upstream sent none")

	wire, err = json.Marshal(AnthropicUsage{InputTokens: 1, CacheCreation: &AnthropicCacheCreation{Ephemeral5mInputTokens: 100, Ephemeral1hInputTokens: 50}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"input_tokens":1,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":50}}`, string(wire))
}
