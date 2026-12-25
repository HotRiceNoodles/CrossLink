package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tool call cut by max_tokens arrives with half a JSON document as its
// arguments. The answer carrying it still has to reach the client: a
// message with stop_reason max_tokens and an empty input on the tool_use
// block. It used to go out as a 500 "marshal failed" — the arguments were
// copied into the block verbatim, so the response would not marshal — and
// the upstream's tokens were never booked.
func TestOpenAIToAnthropic_ToolCallCutByMaxTokens_IsDelivered(t *testing.T) {
	t.Parallel()
	resp := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		FinishReason: "length",
		Message: domain.OpenAIMessage{ToolCalls: []domain.OpenAIToolCall{
			{ID: "call_cut", Type: "function", Function: domain.OpenAIFunctionCall{Name: "get_weather", Arguments: `{"city":"Par`}},
		}},
	}}, Usage: domain.OpenAIUsage{PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42}}

	got, err := OpenAIToAnthropic(resp, "claude-sonnet-4-20250514")
	require.NoError(t, err)
	_, err = json.Marshal(got)
	require.NoError(t, err, "the response must marshal: this failure reached the client as a 500")
	assert.Equal(t, "max_tokens", got.StopReason)
	require.Len(t, got.Content, 1)
	assert.Equal(t, "tool_use", got.Content[0].Type)
	assert.Equal(t, "call_cut", got.Content[0].ID)
	assert.Equal(t, "get_weather", got.Content[0].Name)
	assert.JSONEq(t, `{}`, string(got.Content[0].Input))
	assert.Equal(t, 30, got.Usage.InputTokens)
	assert.Equal(t, 12, got.Usage.OutputTokens)
}

// The same call replayed in a later turn's history — an agent sends back
// what it received, cut arguments included — must not empty the assistant
// message it belongs to (the block would not marshal, and the error of that
// marshal was dropped).
func TestOpenAIToAnthropicRequest_ToolCallCutInHistory_KeepsTheMessage(t *testing.T) {
	t.Parallel()
	const cut = `{"city":"Par`

	back, err := OpenAIToAnthropicRequest(&domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(32), Messages: []domain.OpenAIMessage{
		{Role: "user", Content: "weather in Paris?"},
		{Role: "assistant", ToolCalls: []domain.OpenAIToolCall{{ID: "call_cut", Type: "function", Function: domain.OpenAIFunctionCall{Name: "get_weather", Arguments: cut}}}},
		{Role: "tool", ToolCallID: "call_cut", Content: "the call was cut short"},
	}})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(back.Messages), 3)
	var blocks []domain.ContentBlock
	require.NoError(t, json.Unmarshal(back.Messages[1].Content, &blocks), "the assistant message's content must be a list of blocks")
	require.Len(t, blocks, 1)
	assert.Equal(t, "tool_use", blocks[0].Type)
	assert.Equal(t, "call_cut", blocks[0].ID)
	assert.JSONEq(t, `{}`, string(blocks[0].Input))

	// A whole call in the same history keeps its arguments.
	back, err = OpenAIToAnthropicRequest(&domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(32), Messages: []domain.OpenAIMessage{
		{Role: "user", Content: "weather in Paris?"},
		{Role: "assistant", ToolCalls: []domain.OpenAIToolCall{{ID: "call_whole", Type: "function", Function: domain.OpenAIFunctionCall{Name: "get_weather", Arguments: `{"city":"Paris","unit":"c"}`}}}},
	}})
	require.NoError(t, err)
	blocks = nil
	require.NoError(t, json.Unmarshal(back.Messages[1].Content, &blocks))
	require.Len(t, blocks, 1)
	assert.JSONEq(t, `{"city":"Paris","unit":"c"}`, string(blocks[0].Input))
}

// Arguments that are JSON but not an object are no tool input either: a
// tool_use input always has to be a JSON object.
func TestOpenAIToAnthropic_ToolCallWithNonObjectArguments_IsTheEmptyObjectInput(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]string{
		"an array":               `[{"city":"Paris"}]`,
		"a string":               `"Paris"`,
		"a number":               `42`,
		"true":                   `true`,
		"an unterminated object": `{"city":"Paris"`,
		"not JSON at all":        `city=Paris`,
	} {
		args := args
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
				FinishReason: "tool_calls",
				Message:      domain.OpenAIMessage{ToolCalls: []domain.OpenAIToolCall{{ID: "call_1", Type: "function", Function: domain.OpenAIFunctionCall{Name: "get_weather", Arguments: args}}}},
			}}}
			got, err := OpenAIToAnthropic(resp, "claude-sonnet-4-20250514")
			require.NoError(t, err)
			_, err = json.Marshal(got)
			require.NoError(t, err)
			require.Len(t, got.Content, 1)
			assert.JSONEq(t, `{}`, string(got.Content[0].Input))
		})
	}
}
