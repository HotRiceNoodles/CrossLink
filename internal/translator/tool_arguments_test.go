package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tool call's arguments have to be a JSON object on every wire — an
// Anthropic tool_use input, an OpenAI function.arguments string. A client or
// an upstream that sends none (absent, or null) gets the empty object rather
// than something the other side refuses: an empty string is not JSON.

func TestAnthropicToOpenAI_ToolUseWithoutInput_IsTheEmptyObject(t *testing.T) {
	t.Parallel()

	req := &domain.AnthropicRequest{Model: "m", MaxTokens: 32, Messages: []domain.AnthropicMessage{
		{Role: "user", Content: raw(`"read it"`)},
		{Role: "assistant", Content: raw(`[
			{"type":"tool_use","id":"toolu_1","name":"read"},
			{"type":"tool_use","id":"toolu_2","name":"grep","input":null},
			{"type":"tool_use","id":"toolu_3","name":"glob","input":{"pattern":"*.go"}}
		]`)},
	}}
	got, err := AnthropicToOpenAI(req, "m")
	require.NoError(t, err)
	calls := got.Messages[1].ToolCalls
	require.Len(t, calls, 3)
	for i, want := range []string{`{}`, `{}`, `{"pattern":"*.go"}`} {
		assert.JSONEq(t, want, calls[i].Function.Arguments, "call %d", i+1)
	}
}

func TestAnthropicToOpenAIResponse_ToolUseWithoutInput_IsTheEmptyObject(t *testing.T) {
	t.Parallel()

	resp := &domain.AnthropicResponse{Content: []domain.ContentBlock{
		{Type: "tool_use", ID: "toolu_1", Name: "read"},
		{Type: "tool_use", ID: "toolu_2", Name: "grep", Input: json.RawMessage(`null`)},
	}}
	got, err := AnthropicToOpenAIResponse(resp)
	require.NoError(t, err)
	calls := got.Choices[0].Message.ToolCalls
	require.Len(t, calls, 2)
	assert.Equal(t, `{}`, calls[0].Function.Arguments)
	assert.Equal(t, `{}`, calls[1].Function.Arguments)
}

func TestOpenAIToAnthropic_ToolCallWithoutAnObject_IsTheEmptyObjectInput(t *testing.T) {
	t.Parallel()

	// An assistant message in the history.
	back, err := OpenAIToAnthropicRequest(&domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(32), Messages: []domain.OpenAIMessage{
		{Role: "user", Content: "read it"},
		{Role: "assistant", ToolCalls: []domain.OpenAIToolCall{
			{ID: "call_1", Type: "function", Function: domain.OpenAIFunctionCall{Name: "read", Arguments: ""}},
			{ID: "call_2", Type: "function", Function: domain.OpenAIFunctionCall{Name: "grep", Arguments: "null"}},
			{ID: "call_3", Type: "function", Function: domain.OpenAIFunctionCall{Name: "glob", Arguments: `{"pattern":"*.go"}`}},
		}},
	}})
	require.NoError(t, err)
	var blocks []domain.ContentBlock
	require.NoError(t, json.Unmarshal(back.Messages[1].Content, &blocks))
	require.Len(t, blocks, 3)
	for i, want := range []string{`{}`, `{}`, `{"pattern":"*.go"}`} {
		assert.JSONEq(t, want, string(blocks[i].Input), "call %d", i+1)
	}

	// A call in a response.
	resp, err := OpenAIToAnthropic(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		FinishReason: "tool_calls",
		Message: domain.OpenAIMessage{ToolCalls: []domain.OpenAIToolCall{
			{ID: "call_9", Type: "function", Function: domain.OpenAIFunctionCall{Name: "read", Arguments: "null"}},
		}},
	}}}, "m")
	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	assert.JSONEq(t, `{}`, string(resp.Content[0].Input))
}

// A text block beside tool results becomes a user message after the tool
// messages. An empty one carries nothing, so no empty user message is sent
// for it — strict upstreams refuse empty content.
func TestAnthropicToOpenAI_EmptyTextBesideToolResults_IsNotAnEmptyUserMessage(t *testing.T) {
	t.Parallel()

	translate := func(userContent string) *domain.OpenAIRequest {
		t.Helper()
		got, err := AnthropicToOpenAI(&domain.AnthropicRequest{Model: "m", MaxTokens: 32, Messages: []domain.AnthropicMessage{
			{Role: "assistant", Content: raw(`[{"type":"tool_use","id":"toolu_1","name":"read","input":{}}]`)},
			{Role: "user", Content: raw(userContent)},
		}}, "m")
		require.NoError(t, err)
		return got
	}

	got := translate(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"},{"type":"text","text":""}]`)
	if assert.Len(t, got.Messages, 2, "%+v", got.Messages) {
		assert.Equal(t, "tool", got.Messages[1].Role)
	}

	// A prompt-cache marker on that block is something to deliver.
	got = translate(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"},{"type":"text","text":"","cache_control":{"type":"ephemeral"}}]`)
	require.Len(t, got.Messages, 3)
	assert.JSONEq(t, `{"type":"ephemeral"}`, string(got.Messages[2].CacheMarker))

	// Text that says something is delivered after the tool message.
	got = translate(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"},{"type":"text","text":"thanks"}]`)
	require.Len(t, got.Messages, 3)
	assert.Equal(t, "user", got.Messages[2].Role)
	assert.Equal(t, "thanks", got.Messages[2].Content)

	// Same-protocol round trip: the empty block is gone, the result is back.
	back := roundTripMessages(t, `[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"read","input":{}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"},{"type":"text","text":""}]}]`)
	require.Len(t, back, 2)
	assert.Equal(t, []string{"tool_result"}, types(t, back[1]))
}
