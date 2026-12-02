package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamTranslator_DefersMessageDeltaForTrailingOpenAIUsage(t *testing.T) {
	t.Parallel()
	st := NewStreamTranslator("msg_u1", "claude-sonnet-4", 12) // seed estimate

	ev := st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))
	require.Equal(t, []string{"message_start"}, eventTypes(ev))

	ev = st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}]}`))
	require.Equal(t, []string{"content_block_start", "content_block_delta"}, eventTypes(ev))

	// finish_reason arrives BEFORE trailing usage chunk (standard OpenAI include_usage).
	ev = st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))
	require.Equal(t, []string{"content_block_stop"}, eventTypes(ev))

	// Trailing usage-only chunk delivers authoritative usage and closes the Anthropic stream.
	ev = st.TranslateChunk(chunk(`{"id":"c1","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":600}}}`))
	require.Equal(t, []string{"message_delta", "message_stop"}, eventTypes(ev))

	var md struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage struct {
			InputTokens          int `json:"input_tokens"`
			OutputTokens         int `json:"output_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal(ev[0].Data, &md))
	assert.Equal(t, "end_turn", md.Delta.StopReason)
	assert.Equal(t, 400, md.Usage.InputTokens)          // uncached = 1000 - 600
	assert.Equal(t, 50, md.Usage.OutputTokens)          // authoritative, not estimate
	assert.Equal(t, 600, md.Usage.CacheReadInputTokens) // surfaced to client

	// Gateway internal accounting keeps total input = 1000 (OpenAI/billing convention).
	assert.Equal(t, 1000, st.InputTokens())
	assert.Equal(t, 50, st.OutputTokens())
	assert.Equal(t, 600, st.CacheReadTokens())
	assert.True(t, st.UsageSeen())

	// Subsequent [DONE] emits nothing (already stateDone).
	assert.Nil(t, st.TranslateChunk(doneChunk()))
}

func TestStreamTranslator_UsageOnlyChunkDoesNotClobberPriorInput(t *testing.T) {
	t.Parallel()
	st := NewStreamTranslator("msg_u2", "claude-sonnet-4", 0)

	// First chunk carries full input + cache usage (e.g. from Anthropic message_start).
	st.TranslateChunk(domain.SSEChunk{Chunk: &domain.OpenAIChunk{
		ID: "c1", Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Role: "assistant"}}},
		Usage: &domain.OpenAIChunkUsage{
			PromptTokens:        1800,
			PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 600},
			CacheCreationTokens: 200,
		},
	}})

	// Partial usage-only chunk with PromptTokens=0 must NOT wipe prior input/cache counts.
	st.TranslateChunk(domain.SSEChunk{Chunk: &domain.OpenAIChunk{
		ID:    "c1",
		Usage: &domain.OpenAIChunkUsage{CompletionTokens: 42},
	}})

	assert.Equal(t, 1800, st.InputTokens())
	assert.Equal(t, 42, st.OutputTokens())
	assert.Equal(t, 600, st.CacheReadTokens())
	assert.Equal(t, 200, st.CacheCreationTokens())
}

func TestStreamTranslator_AnthropicRoundTripPreservesSplitUsageAndZeroBasedToolIndex(t *testing.T) {
	t.Parallel()
	rev := NewReverseStreamTranslator()
	fwd := NewStreamTranslator("msg_rt", "claude-sonnet-4", 0)

	// 1. message_start with cache read + write
	startChunks := rev.TranslateEvent("message_start", []byte(`{"type":"message_start","message":{"id":"m1","model":"claude-sonnet-4","usage":{"input_tokens":1000,"output_tokens":1,"cache_read_input_tokens":600,"cache_creation_input_tokens":200}}}`))
	require.Len(t, startChunks, 1)
	assert.Equal(t, 1800, startChunks[0].Chunk.Usage.PromptTokens)
	require.NotNil(t, startChunks[0].Chunk.Usage.PromptTokensDetails)
	assert.Equal(t, 600, startChunks[0].Chunk.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 200, startChunks[0].Chunk.Usage.CacheCreationTokens)

	startEvents := fwd.TranslateChunk(startChunks[0])
	require.Len(t, startEvents, 1)
	var ms struct {
		Message struct {
			Usage domain.AnthropicUsage `json:"usage"`
		} `json:"message"`
	}
	require.NoError(t, json.Unmarshal(startEvents[0].Data, &ms))
	assert.Equal(t, 1000, ms.Message.Usage.InputTokens)
	assert.Equal(t, 600, ms.Message.Usage.CacheReadInputTokens)
	assert.Equal(t, 200, ms.Message.Usage.CacheCreationInputTokens)

	// 2. thinking (block 0) + text (block 1) + tool_use (block 2) -> OpenAI tool_calls[].index must be 0!
	rev.TranslateEvent("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`))
	rev.TranslateEvent("content_block_start", []byte(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`))
	toolStartChunks := rev.TranslateEvent("content_block_start", []byte(`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup"}}`))
	require.Len(t, toolStartChunks, 1)
	require.Len(t, toolStartChunks[0].Chunk.Choices[0].Delta.ToolCalls, 1)
	assert.Equal(t, 0, toolStartChunks[0].Chunk.Choices[0].Delta.ToolCalls[0].Index)
	for _, c := range toolStartChunks {
		fwd.TranslateChunk(c)
	}
	toolArgChunks := rev.TranslateEvent("content_block_delta", []byte(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"hi\"}"}}`))
	require.Len(t, toolArgChunks, 1)
	assert.Equal(t, 0, toolArgChunks[0].Chunk.Choices[0].Delta.ToolCalls[0].Index)
	for _, c := range toolArgChunks {
		fwd.TranslateChunk(c)
	}

	// 3. message_delta updating cumulative counts + compaction iterations
	deltaChunks := rev.TranslateEvent("message_delta", []byte(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"input_tokens":1000,"output_tokens":50,"cache_read_input_tokens":600,"cache_creation_input_tokens":200,"iterations":[{"type":"compaction","input_tokens":500,"output_tokens":20},{"type":"message","input_tokens":1000,"output_tokens":50,"cache_read_input_tokens":600,"cache_creation_input_tokens":200}]}}`))
	require.Len(t, deltaChunks, 1)
	// Internal billing folds both iterations: (500) + (1000+600+200) = 2300, out = 20+50 = 70.
	assert.Equal(t, 2300, deltaChunks[0].Chunk.Usage.PromptTokens)
	assert.Equal(t, 70, deltaChunks[0].Chunk.Usage.CompletionTokens)

	deltaEvents := fwd.TranslateChunk(deltaChunks[0])
	assert.Equal(t, 2300, fwd.InputTokens())
	assert.Equal(t, 70, fwd.OutputTokens())
	assert.Equal(t, 600, fwd.CacheReadTokens())
	assert.Equal(t, 200, fwd.CacheCreationTokens())

	var md struct {
		Usage domain.AnthropicUsage `json:"usage"`
	}
	foundDelta := false
	for _, e := range deltaEvents {
		if e.Event == "message_delta" {
			require.NoError(t, json.Unmarshal(e.Data, &md))
			foundDelta = true
		}
	}
	require.True(t, foundDelta)
	// Client receives faithful top-level Anthropic usage + iterations array.
	assert.Equal(t, 1000, md.Usage.InputTokens)
	assert.Equal(t, 50, md.Usage.OutputTokens)
	assert.Len(t, md.Usage.Iterations, 2)
}

func TestStreamTranslator_ToolArgumentsEstimatedWhenNoUpstreamUsage(t *testing.T) {
	t.Parallel()
	st := NewStreamTranslator("msg_tool_est", "claude-sonnet-4", 10)
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run","arguments":""}}]}}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"echo hello world\"}"}}]}}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`))
	ev := st.TranslateChunk(doneChunk())
	require.Equal(t, []string{"message_delta", "message_stop"}, eventTypes(ev))
	assert.Greater(t, st.OutputTokens(), 0)
}

func TestReverseStreamTranslator_PreservesMessageStartIterationsAndIterCacheSplit(t *testing.T) {
	t.Parallel()

	rt := NewReverseStreamTranslator()
	start := `{"type":"message_start","message":{"id":"msg_iter","model":"claude-sonnet-4-6","usage":{` +
		`"input_tokens":50,"output_tokens":1,"cache_read_input_tokens":200,"cache_creation_input_tokens":40,` +
		`"iterations":[` +
		`{"type":"compaction","input_tokens":100,"output_tokens":20,"cache_read_input_tokens":50,"cache_creation_input_tokens":150,"cache_creation":{"ephemeral_5m_input_tokens":50,"ephemeral_1h_input_tokens":100}},` +
		`{"type":"message","input_tokens":50,"output_tokens":10,"cache_read_input_tokens":200,"cache_creation_input_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":30}}` +
		`]}}}`
	startChunks := rt.TranslateEvent("message_start", []byte(start))
	require.Len(t, startChunks, 1)
	require.NotNil(t, startChunks[0].Chunk.Usage)
	// input = (100+50+150) + (50+200+40) = 590, output = 30, cache_read = 250, cache_creation = 190, 1h = 130.
	assert.Equal(t, 590, startChunks[0].Chunk.Usage.PromptTokens)
	assert.Equal(t, 190, startChunks[0].Chunk.Usage.CacheCreationTokens)
	assert.Equal(t, 130, startChunks[0].Chunk.Usage.CacheCreation1hTokens())
	assert.Len(t, startChunks[0].Chunk.Usage.AnthropicIterations, 2)

	// Subsequent message_delta omits iterations: translator must preserve the
	// iterations captured on message_start rather than dropping them.
	delta := `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":35}}`
	deltaChunks := rt.TranslateEvent("message_delta", []byte(delta))
	require.Len(t, deltaChunks, 1)
	require.NotNil(t, deltaChunks[0].Chunk.Usage)
	assert.Equal(t, 590, deltaChunks[0].Chunk.Usage.PromptTokens)
	assert.Equal(t, 190, deltaChunks[0].Chunk.Usage.CacheCreationTokens)
	assert.Equal(t, 130, deltaChunks[0].Chunk.Usage.CacheCreation1hTokens())
	assert.Len(t, deltaChunks[0].Chunk.Usage.AnthropicIterations, 2)
}
