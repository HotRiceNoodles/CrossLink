package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Responses API's own wire shapes, which the 3B translation used to read
// through Chat Completions glasses:
//   - tool definitions are FLAT ({"type":"function","name":…}) — decoded as
//     chat's nested shape, every name and schema came out empty;
//   - a forced tool_choice is flat too ({"type":"function","name":…});
//   - a message item without "type" is an "easy input message";
//   - one turn's function_call items are ONE assistant turn on the chat wire;
//   - content parts are input_text / output_text / input_image / input_file.

func responsesRequest(t *testing.T, body string) *domain.ResponsesRequest {
	t.Helper()
	var req domain.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	return &req
}

func TestResponsesToOpenAI_FlatToolDefinitionsTranslate(t *testing.T) {
	t.Parallel()

	req := responsesRequest(t, `{"model":"m","input":"weather in Osaka?","tools":[
		{"type":"function","name":"get_weather","description":"Weather lookup","parameters":{"type":"object","properties":{"city":{"type":"string"}}},"strict":true},
		{"type":"web_search"}]}`)
	out, err := ResponsesToOpenAI(req)
	require.NoError(t, err)

	require.Len(t, out.Tools, 1, "the function tool translates, the builtin is skipped: %+v", out.Tools)
	assert.Equal(t, "get_weather", out.Tools[0].Function.Name)
	assert.Equal(t, "Weather lookup", out.Tools[0].Function.Description)
	assert.JSONEq(t, `{"type":"object","properties":{"city":{"type":"string"}}}`, string(out.Tools[0].Function.Parameters))
	require.NotNil(t, out.Tools[0].Function.Strict)
	assert.True(t, *out.Tools[0].Function.Strict)

	// The chat (nested) shape is still understood when a client sends it.
	nested := responsesRequest(t, `{"model":"m","input":"hi","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
	out, err = ResponsesToOpenAI(nested)
	require.NoError(t, err)
	require.Len(t, out.Tools, 1)
	assert.Equal(t, "lookup", out.Tools[0].Function.Name)
}

func TestResponsesToOpenAI_ForcedFunctionToolChoiceNestsForChat(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in string }{
		{"forced function", `{"type":"function","name":"get_weather"}`},
		{"auto", `"auto"`},
		{"none", `"none"`},
		{"required", `"required"`},
		{"already chat-shaped", `{"type":"function","function":{"name":"get_weather"}}`},
	} {
		req := responsesRequest(t, `{"model":"m","input":"hi","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}],"tool_choice":`+tc.in+`}`)
		out, err := ResponsesToOpenAI(req)
		require.NoError(t, err, tc.name)
		got, _ := json.Marshal(out.ToolChoice)
		switch tc.name {
		case "forced function", "already chat-shaped":
			assert.JSONEq(t, `{"type":"function","function":{"name":"get_weather"}}`, string(got), tc.name)
		default:
			assert.JSONEq(t, tc.in, string(got), tc.name)
		}
	}
}

func TestResponsesToOpenAI_EasyInputMessageAndContentParts(t *testing.T) {
	t.Parallel()

	// A type-less {role, content} item is a message.
	out, err := ResponsesToOpenAI(responsesRequest(t, `{"model":"m","input":[{"role":"user","content":"hello"}]}`))
	require.NoError(t, err)
	require.Len(t, out.Messages, 1, "an easy input message is not dropped")
	assert.Equal(t, "user", out.Messages[0].Role)
	assert.Equal(t, "hello", out.Messages[0].Content)

	// Text-only parts join into a string (the chat text shape).
	out, err = ResponsesToOpenAI(responsesRequest(t, `{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"what is in"},{"type":"input_text","text":"this picture?"}]}]}`))
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	assert.Equal(t, "what is in\nthis picture?", out.Messages[0].Content, "parts were rendered as a byte slice before")

	// Multimodal parts keep the chat part shapes.
	out, err = ResponsesToOpenAI(responsesRequest(t, `{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"describe"},
		{"type":"input_image","image_url":"https://example.invalid/cat.png"},
		{"type":"input_file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}]}`))
	require.NoError(t, err)
	parts, ok := out.Messages[0].Content.([]any)
	require.True(t, ok, "multimodal content stays a parts array: %v", out.Messages[0].Content)
	require.Len(t, parts, 3)
	assert.Equal(t, map[string]any{"type": "text", "text": "describe"}, parts[0])
	assert.Equal(t, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.invalid/cat.png"}}, parts[1])
	assert.Equal(t, map[string]any{"type": "file", "file": map[string]any{"filename": "a.pdf", "file_data": "data:application/pdf;base64,JVBERi0="}}, parts[2])
}

func TestResponsesToOpenAI_OneTurnOfCallsIsOneAssistantMessage(t *testing.T) {
	t.Parallel()

	out, err := ResponsesToOpenAI(responsesRequest(t, `{"model":"m","input":[
		{"type":"message","role":"user","content":"check both"},
		{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"…"},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking both"}]},
		{"type":"function_call","call_id":"call_a","name":"lookup_a","arguments":"{}"},
		{"type":"function_call","call_id":"call_b","name":"lookup_b","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_a","output":"A"},
		{"type":"function_call_output","call_id":"call_b","output":[{"type":"input_text","text":"B"}]}]}`))
	require.NoError(t, err)

	// user, assistant (text + both calls), tool a, tool b.
	require.Len(t, out.Messages, 4, "%+v", out.Messages)
	assert.Equal(t, "user", out.Messages[0].Role)
	assistant := out.Messages[1]
	assert.Equal(t, "assistant", assistant.Role)
	assert.Equal(t, "checking both", assistant.Content)
	require.Len(t, assistant.ToolCalls, 2, "both calls of the turn ride one assistant message")
	assert.Equal(t, "call_a", assistant.ToolCalls[0].ID)
	assert.Equal(t, "call_b", assistant.ToolCalls[1].ID)
	assert.Equal(t, "tool", out.Messages[2].Role)
	assert.Equal(t, "call_a", out.Messages[2].ToolCallID)
	assert.Equal(t, "A", out.Messages[2].Content)
	assert.Equal(t, "tool", out.Messages[3].Role)
	assert.Equal(t, "call_b", out.Messages[3].ToolCallID)
	assert.Equal(t, "B", out.Messages[3].Content, "a parts-array output becomes its text")
}

// A reasoning item between two calls of one turn does not split the turn:
// the item is dropped, and the calls stay one assistant message.
func TestResponsesToOpenAI_ReasoningBetweenCallsKeepsOneAssistantMessage(t *testing.T) {
	t.Parallel()

	out, err := ResponsesToOpenAI(responsesRequest(t, `{"model":"m","input":[
		{"type":"message","role":"user","content":"check both"},
		{"type":"reasoning","id":"rs_1","summary":[]},
		{"type":"function_call","call_id":"call_a","name":"lookup_a","arguments":"{}"},
		{"type":"reasoning","id":"rs_2","summary":[]},
		{"type":"function_call","call_id":"call_b","name":"lookup_b","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_a","output":"A"},
		{"type":"function_call_output","call_id":"call_b","output":"B"},
		{"type":"reasoning","id":"rs_3","summary":[]},
		{"type":"function_call","call_id":"call_c","name":"lookup_c","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_c","output":"C"}]}`))
	require.NoError(t, err)

	// user, assistant (calls a and b), tool a, tool b, assistant (call c), tool c.
	require.Len(t, out.Messages, 6, "%+v", out.Messages)
	assert.Equal(t, "assistant", out.Messages[1].Role)
	require.Len(t, out.Messages[1].ToolCalls, 2)
	assert.Equal(t, "call_a", out.Messages[1].ToolCalls[0].ID)
	assert.Equal(t, "call_b", out.Messages[1].ToolCalls[1].ID)
	assert.Equal(t, "tool", out.Messages[2].Role)
	assert.Equal(t, "tool", out.Messages[3].Role)
	// A call after the previous turn's outputs is a turn of its own.
	assert.Equal(t, "assistant", out.Messages[4].Role)
	require.Len(t, out.Messages[4].ToolCalls, 1)
	assert.Equal(t, "call_c", out.Messages[4].ToolCalls[0].ID)
	assert.Equal(t, "tool", out.Messages[5].Role)
	assert.Equal(t, "call_c", out.Messages[5].ToolCallID)
}
