package translator

import (
	"fmt"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
)

// What counts as the model's first writing on the Responses wire — the
// passthrough streams of the gateway's /v1/responses and of the admin
// playground, which used to record no first token at all.
func TestResponsesEventWrote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		typ     string
		payload string
		want    bool
	}{
		{"the stream opening", "response.created", `{"type":"response.created","response":{"id":"r","output":[]}}`, false},
		{"in progress", "response.in_progress", `{"type":"response.in_progress","response":{"id":"r","output":[]}}`, false},
		{"a message item being added", "response.output_item.added", `{"type":"response.output_item.added","item":{"type":"message","id":"m","role":"assistant","content":[]}}`, false},
		{"an empty part being added", "response.content_part.added", `{"type":"response.content_part.added","item_id":"m","part":{"type":"output_text","text":""}}`, false},
		{"a delta that carries nothing", "response.output_text.delta", `{"type":"response.output_text.delta","item_id":"m","delta":""}`, false},
		{"reply text", "response.output_text.delta", `{"type":"response.output_text.delta","item_id":"m","delta":"o"}`, true},
		{"reasoning text", "response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","item_id":"rs","delta":"t"}`, true},
		{"a reasoning summary", "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","item_id":"rs","delta":"t"}`, true},
		{"a refusal", "response.refusal.delta", `{"type":"response.refusal.delta","item_id":"m","delta":"no"}`, true},
		{"a tool call's arguments", "response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc","delta":"{"}`, true},
		{"interpreter code", "response.code_interpreter_call_code.delta", `{"type":"response.code_interpreter_call_code.delta","item_id":"ci","delta":"print(1)"}`, true},
		{"a tool call being added, with the name the model chose", "response.output_item.added", `{"type":"response.output_item.added","item":{"type":"function_call","id":"fc","name":"get_weather","arguments":""}}`, true},
		{"a custom tool call being added, with its name", "response.output_item.added", `{"type":"response.output_item.added","item":{"type":"custom_tool_call","id":"ct","name":"bash","input":""}}`, true},
		{"a call item without a name", "response.output_item.added", `{"type":"response.output_item.added","item":{"type":"function_call","id":"fc","name":""}}`, false},
		{"a hosted tool's item being added", "response.output_item.added", `{"type":"response.output_item.added","item":{"type":"web_search_call","id":"ws","status":"in_progress"}}`, false},

		// A text that arrives whole, in the event that completes it.
		{"a completed text", "response.output_text.done", `{"type":"response.output_text.done","text":"ok"}`, true},
		{"a completed text that is empty", "response.output_text.done", `{"type":"response.output_text.done","text":""}`, false},
		{"a completed refusal", "response.refusal.done", `{"type":"response.refusal.done","refusal":"no"}`, true},
		{"a completed tool call's arguments", "response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","arguments":"{}"}`, true},
		{"a completed part's text", "response.content_part.done", `{"type":"response.content_part.done","part":{"type":"output_text","text":"ok"}}`, true},
		{"a completed part that is a refusal", "response.content_part.done", `{"type":"response.content_part.done","part":{"type":"refusal","refusal":"no"}}`, true},
		{"a completed part that is empty", "response.content_part.done", `{"type":"response.content_part.done","part":{"type":"output_text","text":""}}`, false},

		// A completed item, and the response a terminal event carries.
		{"a message item completed with its text", "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"ok"}]}}`, true},
		{"a message item completed empty", "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":""}]}}`, false},
		{"an item with no type, completed with text", "response.output_item.done", `{"type":"response.output_item.done","item":{"content":[{"type":"output_text","text":"ok"}]}}`, true},
		{"a reasoning item completed with its summary", "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]}}`, true},
		{"a tool call completed with neither arguments nor code", "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"function_call","name":"get_weather","arguments":""}}`, false},
		{"a tool call completed with its input", "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"custom_tool_call","input":"ls"}}`, true},
		{"a hosted tool completed with what it was asked", "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"web_search_call","queries":["weather"]}}`, true},
		{"a terminal event whose response carries text", "response.completed", `{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`, true},
		{"a terminal event whose response carries nothing", "response.incomplete", `{"type":"response.incomplete","response":{"output":[{"type":"message","content":[]}]}}`, false},
		{"a terminal event with no response", "response.failed", `{"type":"response.failed"}`, false},

		// A payload that cannot be read carries nothing.
		{"an unparsable payload", "response.output_text.delta", `{broken`, false},
		{"a delta that is not a string", "response.output_text.delta", `{"delta":123}`, false},
		{"a completed item that is not JSON", "response.output_item.done", `{"item":not-json}`, false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, ResponsesEventWrote(tc.typ, []byte(tc.payload)))
		})
	}
}

// Every event the tables name is read: one that carries text counts, the same
// one emptied does not. A type missing from the switch would answer false to
// both.
func TestResponsesEventWrote_ReadsEveryEventItNames(t *testing.T) {
	t.Parallel()
	named := map[string]string{}
	for typ := range responsesTextDelta {
		named[typ] = "delta"
	}
	for typ := range responsesArgumentsDelta {
		named[typ] = "delta"
	}
	for typ, field := range responsesDoneTextField {
		named[typ] = field
	}
	named["response.function_call_arguments.done"] = "arguments"
	named["response.mcp_call_arguments.done"] = "arguments"
	for typ, field := range named {
		typ, field := typ, field
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			assert.True(t, ResponsesEventWrote(typ, []byte(fmt.Sprintf(`{"type":%q,%q:"x"}`, typ, field))), "carries text")
			assert.False(t, ResponsesEventWrote(typ, []byte(fmt.Sprintf(`{"type":%q,%q:""}`, typ, field))), "carries nothing")
		})
	}
}

// What counts as the model's first writing in one chat-completions delta —
// the translated Responses lanes and the playground's chat stream.
func TestStreamDeltaWrote(t *testing.T) {
	t.Parallel()
	assert.False(t, StreamDeltaWrote(domain.OpenAIChunkDelta{}))
	assert.False(t, StreamDeltaWrote(domain.OpenAIChunkDelta{Role: "assistant"}))
	assert.True(t, StreamDeltaWrote(domain.OpenAIChunkDelta{Content: "o"}))
	assert.True(t, StreamDeltaWrote(domain.OpenAIChunkDelta{ReasoningContent: "t"}))
	assert.True(t, StreamDeltaWrote(domain.OpenAIChunkDelta{Reasoning: "t"}), "the same text under its other wire name")
	assert.True(t, StreamDeltaWrote(domain.OpenAIChunkDelta{Refusal: "no"}))
	assert.False(t, StreamDeltaWrote(domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{Index: 0, ID: "call_1", Type: "function"}}}), "a tool call's id and type are not the model's writing")
	assert.True(t, StreamDeltaWrote(domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{Function: domain.OpenAIChunkFunctionCall{Name: "f"}}}}))
	assert.True(t, StreamDeltaWrote(domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{Function: domain.OpenAIChunkFunctionCall{Arguments: "{"}}}}))
}
