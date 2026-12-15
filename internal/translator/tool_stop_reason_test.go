package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A turn that carried tool calls ends with stop_reason "tool_use" whatever the
// upstream's finish_reason said. The Anthropic wire ties the two together and
// clients dispatch tools on the stop_reason; a tool_use block left under
// end_turn stays in the history unanswered and fails the next turn. Upstreams
// do not all name it: Gemini reports "stop" for a function call, and a stream
// can end with no finish_reason at all.

const readToolCall = `{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"file_path\":\"a.txt\"}"}}`

// messageDeltaOf returns the stop_reason and usage of the message_delta event.
func messageDeltaOf(t *testing.T, events []domain.SSEEvent) (string, map[string]any) {
	t.Helper()
	for _, e := range events {
		if e.Event != "message_delta" {
			continue
		}
		var evt struct {
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Usage map[string]any `json:"usage"`
		}
		require.NoError(t, json.Unmarshal(e.Data, &evt))
		return evt.Delta.StopReason, evt.Usage
	}
	t.Fatal("no message_delta event")
	return "", nil
}

func TestOpenAIToAnthropic_StopReasonFollowsToolCalls(t *testing.T) {
	t.Parallel()

	call := domain.OpenAIToolCall{ID: "call_1", Type: "function", Function: domain.OpenAIFunctionCall{Name: "Read", Arguments: `{"file_path":"a.txt"}`}}
	for _, tc := range []struct{ finish, want string }{
		{"tool_calls", "tool_use"},
		{"stop", "tool_use"},
		{"unknown_reason", "tool_use"},
		{"", "tool_use"},
		// A truncated or refused tool call must still surface as such.
		{"length", "max_tokens"},
		{"content_filter", "refusal"},
	} {
		t.Run("finish="+tc.finish, func(t *testing.T) {
			resp := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{
				{FinishReason: tc.finish, Message: domain.OpenAIMessage{ToolCalls: []domain.OpenAIToolCall{call}}},
			}}
			got, err := OpenAIToAnthropic(resp, "m")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.StopReason)
		})
	}

	// Without tool calls the mapping is unchanged.
	plain := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{
		{FinishReason: "stop", Message: domain.OpenAIMessage{Content: "ok"}},
	}}
	got, err := OpenAIToAnthropic(plain, "m")
	require.NoError(t, err)
	assert.Equal(t, "end_turn", got.StopReason)
}

func TestStreamTranslator_StopReasonFollowsToolCalls(t *testing.T) {
	t.Parallel()

	t.Run("finish_reason is stop", func(t *testing.T) {
		st := NewStreamTranslator("msg_t1", "m", 0)
		st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[` + readToolCall + `]},"finish_reason":"stop"}]}`))
		stop, _ := messageDeltaOf(t, st.TranslateChunk(doneChunk()))
		assert.Equal(t, "tool_use", stop)
	})

	t.Run("stream ends without a finish_reason", func(t *testing.T) {
		st := NewStreamTranslator("msg_t2", "m", 0)
		st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[` + readToolCall + `]},"finish_reason":null}]}`))
		stop, _ := messageDeltaOf(t, st.OnProviderDisconnect(true))
		assert.Equal(t, "tool_use", stop)
	})

	t.Run("finish_reason is length", func(t *testing.T) {
		st := NewStreamTranslator("msg_t3", "m", 0)
		st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[` + readToolCall + `]},"finish_reason":"length"}]}`))
		stop, _ := messageDeltaOf(t, st.TranslateChunk(doneChunk()))
		assert.Equal(t, "max_tokens", stop)
	})

	t.Run("no tool calls keeps end_turn", func(t *testing.T) {
		st := NewStreamTranslator("msg_t4", "m", 0)
		st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))
		st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":null}]}`))
		stop, _ := messageDeltaOf(t, st.OnProviderDisconnect(true))
		assert.Equal(t, "end_turn", stop)
	})
}
