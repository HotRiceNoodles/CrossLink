package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Newer vLLM builds name the model's reasoning `reasoning`; the standard name
// is reasoning_content. The gateway speaks the standard name outward.

func TestOpenAIResponse_FoldsReasoningIntoReasoningContent(t *testing.T) {
	t.Parallel()

	var resp OpenAIResponse
	require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"message":{"role":"assistant","content":"a","reasoning":"the plan"}}]}`), &resp))
	assert.Equal(t, "the plan", resp.Choices[0].Message.ReasoningContent)
	assert.Empty(t, resp.Choices[0].Message.Reasoning, "folded, not kept beside it")

	wire, err := json.Marshal(&resp)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"reasoning_content":"the plan"`)
	assert.NotContains(t, string(wire), `"reasoning"`, "one name outward")

	// Both on the wire: the standard name wins.
	require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"message":{"reasoning":"other","reasoning_content":"standard"}}]}`), &resp))
	assert.Equal(t, "standard", resp.Choices[0].Message.ReasoningContent)
}

func TestOpenAIChunk_FoldsReasoningIntoReasoningContent(t *testing.T) {
	t.Parallel()

	var chunk OpenAIChunk
	require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"reasoning":"step one"}}]}`), &chunk))
	assert.Equal(t, "step one", chunk.Choices[0].Delta.ReasoningContent)
	assert.Empty(t, chunk.Choices[0].Delta.Reasoning)

	wire, err := json.Marshal(&chunk)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"reasoning_content":"step one"`)
	assert.NotContains(t, string(wire), `"reasoning"`)

	// The standard name keeps working, and every choice is folded.
	require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"reasoning_content":"a"}},{"index":1,"delta":{"reasoning":"b"}}]}`), &chunk))
	assert.Equal(t, "a", chunk.Choices[0].Delta.ReasoningContent)
	assert.Equal(t, "b", chunk.Choices[1].Delta.ReasoningContent)
}

// A request message is the client's own history: whichever name it replayed
// an assistant turn's reasoning under goes back to the upstream as it came.
func TestOpenAIRequest_KeepsTheReasoningNameTheClientSent(t *testing.T) {
	t.Parallel()

	var req OpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","messages":[
		{"role":"assistant","content":"a","reasoning":"under the new name"},
		{"role":"assistant","content":"b","reasoning_content":"under the standard name"}]}`), &req))
	assert.Equal(t, "under the new name", req.Messages[0].ReasoningText())
	assert.Equal(t, "under the standard name", req.Messages[1].ReasoningText())

	wire, err := json.Marshal(&req)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"reasoning":"under the new name"`)
	assert.Contains(t, string(wire), `"reasoning_content":"under the standard name"`)
}

// vLLM reports its KV prefix cache's write count as a non-standard field. The
// gateway records it and does not pass it through to clients.
func TestPromptTokensDetails_CreatedCacheTokensIsReadButNotEmitted(t *testing.T) {
	t.Parallel()

	var resp OpenAIResponse
	require.NoError(t, json.Unmarshal([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,`+
		`"prompt_tokens_details":{"cached_tokens":7,"created_cache_tokens":2304}}}`), &resp))
	assert.Equal(t, 2304, resp.Usage.CreatedCacheTokens())
	assert.Equal(t, 7, resp.Usage.CacheReadTokens())

	wire, err := json.Marshal(&resp)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"cached_tokens":7`)
	assert.NotContains(t, string(wire), "created_cache_tokens", "the client-facing usage keeps its shape")

	// Absent, or not a number: 0, and the standard fields still decode.
	for _, raw := range []string{`{"cached_tokens":3}`, `{"cached_tokens":3,"created_cache_tokens":"many"}`} {
		require.NoError(t, json.Unmarshal([]byte(`{"usage":{"prompt_tokens_details":`+raw+`}}`), &resp))
		assert.Equal(t, 0, resp.Usage.CreatedCacheTokens(), raw)
		assert.Equal(t, 3, resp.Usage.CacheReadTokens(), raw)
	}
	assert.Equal(t, 0, OpenAIUsage{}.CreatedCacheTokens())
}

// The engine's cache-write count can arrive in a frame of its own, apart from
// the cache-read count. Merging frames must keep it the way it keeps the read.
func TestMergeChunkUsage_KeepsEngineCacheCreatedTokensAcrossFrames(t *testing.T) {
	t.Parallel()

	// The write count comes in the later frame, alone.
	got := MergeChunkUsage(
		&OpenAIChunkUsage{PromptTokens: 3000, PromptTokensDetails: &PromptTokensDetails{CachedTokens: 2304}},
		&OpenAIChunkUsage{CompletionTokens: 5, PromptTokensDetails: &PromptTokensDetails{CreatedCacheTokens: 696}},
	)
	if assert.NotNil(t, got.PromptTokensDetails) {
		assert.Equal(t, 2304, got.PromptTokensDetails.CachedTokens, "the read count of the earlier frame stays")
		assert.Equal(t, 696, got.CreatedCacheTokens())
	}

	// The other order: the cumulative frame comes last without the count.
	got = MergeChunkUsage(
		&OpenAIChunkUsage{PromptTokensDetails: &PromptTokensDetails{CreatedCacheTokens: 696}},
		&OpenAIChunkUsage{PromptTokens: 3000, PromptTokensDetails: &PromptTokensDetails{CachedTokens: 2304}},
	)
	if assert.NotNil(t, got.PromptTokensDetails) {
		assert.Equal(t, 2304, got.PromptTokensDetails.CachedTokens)
		assert.Equal(t, 696, got.CreatedCacheTokens(), "a replacing frame does not drop the count the block held")
	}

	// Nothing reported: nothing invented.
	got = MergeChunkUsage(&OpenAIChunkUsage{PromptTokens: 10}, &OpenAIChunkUsage{CompletionTokens: 2})
	assert.Equal(t, 0, got.CreatedCacheTokens())
}
