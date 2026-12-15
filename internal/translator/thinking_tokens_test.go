package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Messages API usage.output_tokens_details.thinking_tokens is the Anthropic
// pair of an OpenAI-shaped usage's completion_tokens_details.reasoning_tokens:
// the share of output tokens spent on reasoning. output_tokens stays the
// inclusive total.

func TestOpenAIToAnthropic_ThinkingTokensSurfaceAsOutputTokensDetails(t *testing.T) {
	t.Parallel()

	respond := func(t *testing.T, usage domain.OpenAIUsage) *domain.AnthropicResponse {
		t.Helper()
		got, err := OpenAIToAnthropic(&domain.OpenAIResponse{
			Choices: []domain.OpenAIChoice{{FinishReason: "stop", Message: domain.OpenAIMessage{Content: "3293"}}},
			Usage:   usage,
		}, "m")
		require.NoError(t, err)
		return got
	}

	got := respond(t, domain.OpenAIUsage{PromptTokens: 43, CompletionTokens: 36,
		CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 30}})
	require.NotNil(t, got.Usage.OutputTokensDetails, "the reasoning share must reach anthropic-facing clients")
	assert.Equal(t, 30, got.Usage.OutputTokensDetails.ThinkingTokens)
	assert.Equal(t, 36, got.Usage.OutputTokens, "output_tokens stays the inclusive total")
	wire, err := json.Marshal(got)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"output_tokens_details":{"thinking_tokens":30}`)

	// Nothing reported, nothing emitted — the response is byte-identical to before.
	got = respond(t, domain.OpenAIUsage{PromptTokens: 43, CompletionTokens: 36})
	assert.Nil(t, got.Usage.OutputTokensDetails)
	wire, err = json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), "output_tokens_details")

	// The API documents thinking_tokens as always ≤ output_tokens, whatever an
	// upstream counted.
	got = respond(t, domain.OpenAIUsage{PromptTokens: 43, CompletionTokens: 36,
		CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 50}})
	require.NotNil(t, got.Usage.OutputTokensDetails)
	assert.Equal(t, 36, got.Usage.OutputTokensDetails.ThinkingTokens)
}

func TestStreamTranslator_ThinkingTokensInMessageDeltaUsage(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_tt", "m", 0)
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"content":"3293"},"finish_reason":null}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))

	// The trailing include_usage frame carries the authoritative reasoning count.
	events := st.TranslateChunk(chunk(`{"id":"c1","choices":[],"usage":{"prompt_tokens":43,"completion_tokens":36,"total_tokens":79,"completion_tokens_details":{"reasoning_tokens":30}}}`))
	_, usage := messageDeltaOf(t, events)
	assert.Equal(t, map[string]any{"thinking_tokens": float64(30)}, usage["output_tokens_details"])
}

func TestStreamTranslator_MessageDeltaUsageOmitsThinkingTokensWhenNoneReported(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_tt0", "m", 0)
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"content":"3293"},"finish_reason":null}]}`))
	st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))

	events := st.TranslateChunk(chunk(`{"id":"c1","choices":[],"usage":{"prompt_tokens":43,"completion_tokens":3,"total_tokens":46,"completion_tokens_details":{"reasoning_tokens":0}}}`))
	_, usage := messageDeltaOf(t, events)
	assert.NotContains(t, usage, "output_tokens_details")
}

func TestAnthropicToOpenAIResponse_ThinkingTokensBecomeReasoningTokens(t *testing.T) {
	t.Parallel()

	base := domain.AnthropicResponse{Content: []domain.ContentBlock{{Type: "text", Text: "hi"}}, StopReason: "end_turn",
		Usage: domain.AnthropicUsage{InputTokens: 10, OutputTokens: 36}}

	withShare := base
	withShare.Usage.OutputTokensDetails = &domain.AnthropicOutputTokensDetails{ThinkingTokens: 30}
	got, err := AnthropicToOpenAIResponse(&withShare)
	require.NoError(t, err)
	require.NotNil(t, got.Usage.CompletionTokensDetails)
	assert.Equal(t, 30, got.Usage.CompletionTokensDetails.ReasoningTokens)
	assert.Equal(t, 36, got.Usage.CompletionTokens)

	got, err = AnthropicToOpenAIResponse(&base)
	require.NoError(t, err)
	assert.Nil(t, got.Usage.CompletionTokensDetails)
}

// Same-protocol round trip: an Anthropic upstream's thinking_tokens must reach
// the anthropic-facing client again after the double translation.
func TestThinkingTokens_SurviveAnthropicStreamRoundTrip(t *testing.T) {
	t.Parallel()

	rev := NewReverseStreamTranslator()
	fwd := NewStreamTranslator("msg_rt_tt", "m", 0)

	for _, c := range rev.TranslateEvent("message_start", []byte(`{"type":"message_start","message":{"id":"m1","model":"m","usage":{"input_tokens":43,"output_tokens":1,"output_tokens_details":{"thinking_tokens":0}}}}`)) {
		fwd.TranslateChunk(c)
	}
	for _, c := range rev.TranslateEvent("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"3293"}}`)) {
		fwd.TranslateChunk(c)
	}

	chunks := rev.TranslateEvent("message_delta", []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":36,"output_tokens_details":{"thinking_tokens":30}}}`))
	require.Len(t, chunks, 1)
	require.NotNil(t, chunks[0].Chunk.Usage.CompletionTokensDetails, "the openai-facing chunk names the share reasoning_tokens")
	assert.Equal(t, 30, chunks[0].Chunk.Usage.CompletionTokensDetails.ReasoningTokens)

	_, usage := messageDeltaOf(t, fwd.TranslateChunk(chunks[0]))
	assert.Equal(t, map[string]any{"thinking_tokens": float64(30)}, usage["output_tokens_details"])
}
