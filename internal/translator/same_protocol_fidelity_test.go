package translator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Messages client served by a Messages upstream gets the answer as the
// upstream wrote it. Everything went through the OpenAI shape and back, and
// that shape cannot hold what came out lost: the citations of a text block,
// the order of the blocks, a stop on a stop sequence (it read as a plain
// end_turn), the sequence itself, and the upstream's message id.

// messagesAnswer is one such answer: a cited text block, a signed thinking
// block, a tool call — in that order — stopped by a stop sequence.
const messagesAnswer = `{
	"id": "msg_01ABCDEF",
	"type": "message",
	"role": "assistant",
	"model": "claude-upstream-name",
	"content": [
		{"type": "text", "text": "It is 21 degrees.", "citations": [{"type": "char_location", "cited_text": "21 degrees", "document_index": 0, "start_char_index": 4, "end_char_index": 13}]},
		{"type": "thinking", "thinking": "look it up", "signature": "sig-abc"},
		{"type": "tool_use", "id": "toolu_01", "name": "get_weather", "input": {"city": "Osaka"}}
	],
	"stop_reason": "stop_sequence",
	"stop_sequence": "User:",
	"usage": {"input_tokens": 10, "output_tokens": 7}
}`

func TestMessagesRoundTrip_TheAnswerComesBackAsWritten(t *testing.T) {
	t.Parallel()

	var upstream domain.AnthropicResponse
	require.NoError(t, json.Unmarshal([]byte(messagesAnswer), &upstream))
	internal, err := AnthropicToOpenAIResponse(&upstream)
	require.NoError(t, err)

	// The OpenAI-shaped view is what it always was: an agent loop on the chat
	// side, the ledger and the toolset observation read it.
	require.Len(t, internal.Choices, 1)
	assert.Equal(t, "It is 21 degrees.", internal.Choices[0].Message.Content)
	assert.Equal(t, "look it up", internal.Choices[0].Message.ReasoningContent)
	assert.Equal(t, "stop", internal.Choices[0].FinishReason, "on the chat wire a stop sequence is a stop")
	assert.Equal(t, "chat.completion", internal.Object)

	back, err := OpenAIToAnthropic(internal, "client-facing-model")
	require.NoError(t, err)
	assert.Equal(t, "msg_01ABCDEF", back.ID, "the upstream's message id, not one of the gateway's")
	assert.Equal(t, "client-facing-model", back.Model, "the name the client asked for")
	assert.Equal(t, "stop_sequence", back.StopReason)
	require.NotNil(t, back.StopSequence)
	assert.Equal(t, "User:", *back.StopSequence)

	wire, err := json.Marshal(back)
	require.NoError(t, err)
	var got struct {
		Content []map[string]json.RawMessage `json:"content"`
	}
	require.NoError(t, json.Unmarshal(wire, &got))
	require.Len(t, got.Content, 3, "three blocks, as the upstream wrote them: %s", string(wire))
	assert.JSONEq(t, `{"type":"text","text":"It is 21 degrees.","citations":[{"type":"char_location","cited_text":"21 degrees","document_index":0,"start_char_index":4,"end_char_index":13}]}`,
		blockJSON(t, got.Content[0]), "the citations are still on the text block")
	assert.Equal(t, "thinking", blockType(t, got.Content[1]))
	assert.Equal(t, `"sig-abc"`, blockField(t, got.Content[1], "signature"), "the thinking block keeps its signature")
	assert.Equal(t, "tool_use", blockType(t, got.Content[2]), "and the order is the upstream's: text, thinking, tool call")
	assert.Equal(t, 10, back.Usage.InputTokens)
	assert.Equal(t, 7, back.Usage.OutputTokens)
}

func blockType(t *testing.T, block map[string]json.RawMessage) string {
	t.Helper()
	var s string
	require.NoError(t, json.Unmarshal(block["type"], &s))
	return s
}

func blockField(t *testing.T, block map[string]json.RawMessage, field string) string {
	t.Helper()
	return string(block[field])
}

func blockJSON(t *testing.T, block map[string]json.RawMessage) string {
	t.Helper()
	raw, err := json.Marshal(block)
	require.NoError(t, err)
	return string(raw)
}

// From any other upstream there is no Messages answer to give back: the reply
// is built from the OpenAI shape, as it always was.
func TestOpenAIToAnthropic_AnswersOfOtherUpstreamsAreBuilt(t *testing.T) {
	t.Parallel()

	back, err := OpenAIToAnthropic(&domain.OpenAIResponse{
		ID: "chatcmpl-xyz", Model: "upstream-name",
		Choices: []domain.OpenAIChoice{{FinishReason: "stop", Message: domain.OpenAIMessage{
			Role: "assistant", Content: "hello", ReasoningContent: "thinking",
		}}},
	}, "client-facing-model")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(back.ID, "msg_"), "the gateway's own id: %q", back.ID)
	assert.NotEqual(t, "chatcmpl-xyz", back.ID)
	assert.Equal(t, "end_turn", back.StopReason)
	assert.Nil(t, back.StopSequence)
	assert.Len(t, back.Content, 2)
	assert.Equal(t, "thinking", back.Content[0].Type)
	assert.Equal(t, "text", back.Content[1].Type)

	// stop_sequence and pause_turn are a plain stop on the way in; only the
	// upstream's own word can tell them apart on the way out.
	for reason, want := range map[string]string{"end_turn": "end_turn", "max_tokens": "max_tokens", "tool_use": "tool_use", "stop_sequence": "stop_sequence", "pause_turn": "pause_turn"} {
		back, err := OpenAIToAnthropic(&domain.OpenAIResponse{
			ID: "msg_01X", AnthropicContent: []domain.ContentBlock{{Type: "text", Text: "cut"}},
			AnthropicStopReason: reason,
			Choices:             []domain.OpenAIChoice{{FinishReason: stopReasonToFinishReason(reason), Message: domain.OpenAIMessage{Content: "cut"}}},
		}, "m")
		require.NoError(t, err)
		assert.Equal(t, want, back.StopReason, reason)
	}
}

// The same on a stream: the frame that says how the turn ended carries the
// upstream's words beside the finish_reason, and the client's message_delta
// says them.
func TestMessagesStream_TheEndingComesBackAsWritten(t *testing.T) {
	t.Parallel()

	reverse := NewReverseStreamTranslator()
	forward := NewStreamTranslator("msg_01STREAM", "client-facing-model", 0)
	var events []domain.SSEEvent
	feed := func(eventType, data string) {
		// Not every Messages event has a chat frame (a text block's start does
		// not): only the ones that carry something must.
		chunks := reverse.TranslateEvent(eventType, []byte(data))
		if eventType != "content_block_start" && eventType != "content_block_stop" {
			require.NotEmpty(t, chunks, eventType)
		}
		for _, c := range chunks {
			events = append(events, forward.TranslateChunk(c)...)
		}
	}
	feed("message_start", `{"type":"message_start","message":{"id":"msg_01STREAM","model":"claude","usage":{"input_tokens":10,"output_tokens":1}}}`)
	feed("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	feed("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"It is 21 degrees."}}`)
	feed("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" It is windy.","citations":[{"type":"web_search_result_location","url":"https://example.test/weather","title":"Weather"}]}}`)
	feed("content_block_stop", `{"type":"content_block_stop","index":0}`)
	feed("message_delta", `{"type":"message_delta","delta":{"stop_reason":"stop_sequence","stop_sequence":"User:"},"usage":{"output_tokens":7}}`)
	feed("message_stop", `{"type":"message_stop"}`)

	var delta string
	var stops int
	for _, ev := range events {
		if ev.Event == "message_delta" {
			delta = string(ev.Data)
		}
		if ev.Event == "message_stop" {
			stops++
		}
	}
	require.NotEmpty(t, delta, "the stream is closed with a message_delta")
	var d struct {
		Delta struct {
			StopReason   string  `json:"stop_reason"`
			StopSequence *string `json:"stop_sequence"`
		} `json:"delta"`
		Usage struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal([]byte(delta), &d))
	assert.Equal(t, "stop_sequence", d.Delta.StopReason)
	require.NotNil(t, d.Delta.StopSequence)
	assert.Equal(t, "User:", *d.Delta.StopSequence)
	assert.Equal(t, 7, d.Usage.OutputTokens)
	assert.Equal(t, 1, stops)
	assert.Equal(t, "msg_01STREAM", forward.messageID, "message_start carries the upstream's id")

	// A cited sentence keeps its sources; an uncited one is the plain delta.
	var deltas []string
	for _, ev := range events {
		if ev.Event == "content_block_delta" {
			deltas = append(deltas, string(ev.Data))
		}
	}
	assert.Len(t, deltas, 2)
	assert.JSONEq(t, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"It is 21 degrees."}}`, deltas[0])
	assert.JSONEq(t, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" It is windy.","citations":[{"type":"web_search_result_location","url":"https://example.test/weather","title":"Weather"}]}}`, deltas[1])

	// An OpenAI upstream's stream has only a finish_reason to go by.
	events = nil
	st := NewStreamTranslator("chatcmpl-1", "m", 0)
	events = append(events, st.TranslateChunk(chunk(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`))...)
	events = append(events, st.TranslateChunk(chunk(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))...)
	events = append(events, st.TranslateChunk(doneChunk())...)
	delta = ""
	for _, ev := range events {
		if ev.Event == "message_delta" {
			delta = string(ev.Data)
		}
	}
	assert.Contains(t, delta, `"stop_reason":"end_turn"`)
	assert.Contains(t, delta, `"stop_sequence":null`)
}

// The OpenAI-shaped fields an Anthropic upstream fills are not written back
// into: its finish_reason still follows the mapping the chat side reads.
func TestAnthropicToOpenAIResponse_FinishReasonUnchanged(t *testing.T) {
	t.Parallel()

	for reason, want := range map[string]string{"end_turn": "stop", "max_tokens": "length", "tool_use": "tool_calls", "refusal": "content_filter", "stop_sequence": "stop", "pause_turn": "stop"} {
		resp, err := AnthropicToOpenAIResponse(&domain.AnthropicResponse{
			ID: "msg_1", StopReason: reason, Content: []domain.ContentBlock{{Type: "text", Text: "x"}},
		})
		require.NoError(t, err)
		assert.Equal(t, want, resp.Choices[0].FinishReason, reason)
		assert.Equal(t, reason, resp.AnthropicStopReason)
		assert.Equal(t, "msg_1", resp.ID)
	}
}
