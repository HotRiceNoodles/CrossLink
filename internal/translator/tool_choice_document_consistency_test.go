package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Protocol-shape fixes on the request translation round trip:
//   - tool_choice none must stay none (it decoded to auto, letting the model
//     call tools the client had switched off);
//   - disable_parallel_tool_use is OpenAI's parallel_tool_calls=false;
//   - document blocks are not dropped: an OpenAI upstream gets them as file /
//     text parts, a same-protocol upstream gets the originals back verbatim;
//   - tool_result.is_error and the assistant prompt-cache marker survive the
//     carried-thinking path.

func anthropicToOpenAIT(t *testing.T, raw string) *domain.OpenAIRequest {
	t.Helper()
	var req domain.AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	out, err := AnthropicToOpenAI(&req, "m")
	require.NoError(t, err)
	return out
}

// roundTrip rebuilds the Anthropic request a same-protocol upstream receives.
func roundTrip(t *testing.T, raw string) (*domain.OpenAIRequest, *domain.AnthropicRequest) {
	t.Helper()
	oai := anthropicToOpenAIT(t, raw)
	back, err := OpenAIToAnthropicRequest(oai)
	require.NoError(t, err)
	return oai, back
}

func assertJSONEqual(t *testing.T, want string, got json.RawMessage) {
	t.Helper()
	require.NotEmpty(t, got)
	assert.JSONEq(t, want, string(got))
}

const oneTool = `{"name":"get_weather","description":"Weather lookup","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}`

func TestToolChoice_NoneStaysNone(t *testing.T) {
	t.Parallel()

	oai, back := roundTrip(t, `{"model":"m","max_tokens":64,"tools":[`+oneTool+`],"tool_choice":{"type":"none"},"messages":[{"role":"user","content":"hi"}]}`)
	assert.Equal(t, "none", oai.ToolChoice, "OpenAI has the same value with the same meaning")
	assertJSONEqual(t, `{"type":"none"}`, back.ToolChoice)
}

func TestToolChoice_DisableParallelToolUseMapsToParallelToolCalls(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ anthropic, openai, back string }{
		{`{"type":"any","disable_parallel_tool_use":true}`, "required", `{"type":"any","disable_parallel_tool_use":true}`},
		{`{"type":"tool","name":"get_weather","disable_parallel_tool_use":true}`, `{"type":"function","function":{"name":"get_weather"}}`, `{"type":"tool","name":"get_weather","disable_parallel_tool_use":true}`},
		// Without the switch nothing is invented in either direction.
		{`{"type":"any"}`, "required", `{"type":"any"}`},
	} {
		oai, back := roundTrip(t, `{"model":"m","max_tokens":64,"tools":[`+oneTool+`],"tool_choice":`+tc.anthropic+`,"messages":[{"role":"user","content":"hi"}]}`)
		if tc.openai[0] == '{' {
			b, _ := json.Marshal(oai.ToolChoice)
			assert.JSONEq(t, tc.openai, string(b))
		} else {
			assert.Equal(t, tc.openai, oai.ToolChoice)
		}
		assertJSONEqual(t, tc.back, back.ToolChoice)
	}

	// parallel_tool_calls=false is only expressible on Anthropic's forced choices.
	back, err := OpenAIToAnthropicRequest(&domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
		Tools:      []domain.OpenAITool{{Type: "function", Function: domain.OpenAIFunctionDef{Name: "f", Parameters: json.RawMessage(`{}`)}}},
		ToolChoice: "auto", ParallelToolCalls: boolPtr(false)})
	require.NoError(t, err)
	assertJSONEqual(t, `{"type":"auto"}`, back.ToolChoice)
}

const pdfDocument = `{"type":"document","title":"report.pdf","context":"the quarterly report","cache_control":{"type":"ephemeral"},` +
	`"source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjcK"}}`

func TestDocumentBlock_ForwardBecomesFilePartAndReverseIsVerbatim(t *testing.T) {
	t.Parallel()

	oai, back := roundTrip(t, `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[`+
		`{"type":"text","text":"Summarize this"},`+pdfDocument+`]}]}`)

	// OpenAI shape: a text part and a file part carrying the base64 data URL.
	parts, ok := oai.Messages[0].Content.([]any)
	require.True(t, ok, "content becomes a parts array: %v", oai.Messages[0].Content)
	require.Len(t, parts, 2)
	file, ok := parts[1].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "file", file["type"])
	assert.Equal(t, map[string]any{"filename": "report.pdf", "file_data": "data:application/pdf;base64,JVBERi0xLjcK"}, file["file"])
	// The original bytes ride along for a same-protocol upstream.
	require.Len(t, oai.Messages[0].DocumentBlocks, 1)
	assertJSONEqual(t, pdfDocument, oai.Messages[0].DocumentBlocks[0])

	// Same-protocol upstream: the document comes back verbatim (title,
	// context and cache_control included), not as a rebuilt block.
	var blocks []json.RawMessage
	require.NoError(t, json.Unmarshal(back.Messages[0].Content, &blocks))
	require.Len(t, blocks, 2)
	assert.Equal(t, pdfDocument, string(blocks[1]))
}

func TestDocumentBlock_TextSourceBecomesTextPart(t *testing.T) {
	t.Parallel()

	oai, back := roundTrip(t, `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[`+
		`{"type":"document","title":"notes","source":{"type":"text","media_type":"text/plain","content":"plain notes"}},`+
		`{"type":"text","text":"and my question"}]}]}`)

	// The client's own text leads; the document's text follows as a text part.
	parts := oai.Messages[0].Content.([]any)
	require.Len(t, parts, 2)
	assert.Equal(t, map[string]any{"type": "text", "text": "and my question"}, parts[0])
	assert.Equal(t, map[string]any{"type": "text", "text": "plain notes"}, parts[1])

	// Same-protocol upstream: the original document once — the derived text
	// part is not duplicated beside it.
	var blocks []json.RawMessage
	require.NoError(t, json.Unmarshal(back.Messages[0].Content, &blocks))
	require.Len(t, blocks, 2)
	assert.JSONEq(t, `{"type":"text","text":"and my question"}`, string(blocks[0]))
	assert.JSONEq(t, `{"type":"document","title":"notes","source":{"type":"text","media_type":"text/plain","content":"plain notes"}}`, string(blocks[1]))
}

// OpenAI-inbound file part → Anthropic document block (the other direction).
func TestOpenAIFilePart_BecomesAnthropicDocumentBlock(t *testing.T) {
	t.Parallel()

	var req domain.OpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[`+
		`{"type":"text","text":"Summarize"},{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}]}`), &req))
	back, err := OpenAIToAnthropicRequest(&req)
	require.NoError(t, err)

	var blocks []json.RawMessage
	require.NoError(t, json.Unmarshal(back.Messages[0].Content, &blocks))
	require.Len(t, blocks, 2)
	assert.JSONEq(t, `{"type":"document","title":"a.pdf","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}`, string(blocks[1]))
}

func TestToolResult_IsErrorAndDocumentsSurviveRoundTrip(t *testing.T) {
	t.Parallel()

	toolResult := `{"type":"tool_result","tool_use_id":"tu_1","is_error":true,"content":[` +
		`{"type":"text","text":"failed, see attached"},{"type":"document","title":"err.pdf","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}`
	oai, back := roundTrip(t, `{"model":"m","max_tokens":64,"messages":[
		{"role":"user","content":"run it"},
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"f","input":{}}]},
		{"role":"user","content":[`+toolResult+`]}]}`)

	// OpenAI shape: tool message with a parts array (text + file), the error flag carried.
	var tool *domain.OpenAIMessage
	for i := range oai.Messages {
		if oai.Messages[i].Role == "tool" {
			tool = &oai.Messages[i]
		}
	}
	require.NotNil(t, tool)
	assert.True(t, tool.ToolResultIsError)
	parts := tool.Content.([]any)
	require.Len(t, parts, 2)
	assert.Equal(t, "file", parts[1].(map[string]any)["type"])
	require.Len(t, tool.DocumentBlocks, 1)

	// Same-protocol upstream: is_error and the original document are back.
	var blocks []domain.ContentBlock
	require.NoError(t, json.Unmarshal(back.Messages[len(back.Messages)-1].Content, &blocks))
	require.Len(t, blocks, 1)
	assert.True(t, blocks[0].IsError, "the model is told the tool call failed")
	nested, err := json.Marshal(blocks[0].Content)
	require.NoError(t, err)
	var nestedBlocks []json.RawMessage
	require.NoError(t, json.Unmarshal(nested, &nestedBlocks))
	require.Len(t, nestedBlocks, 2)
	assert.JSONEq(t, `{"type":"document","title":"err.pdf","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}`, string(nestedBlocks[1]))
}

func TestAssistantCacheMarkerRestoredOnCarriedThinkingPath(t *testing.T) {
	t.Parallel()

	_, back := roundTrip(t, `{"model":"m","max_tokens":64,"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"tool_use","id":"tu_1","name":"f","input":{},"cache_control":{"type":"ephemeral"}}]}]}`)

	var blocks []domain.ContentBlock
	require.NoError(t, json.Unmarshal(back.Messages[1].Content, &blocks))
	require.Len(t, blocks, 2)
	assert.Equal(t, "thinking", blocks[0].Type)
	assert.Equal(t, "sig", blocks[0].Signature)
	// The marker belonged to the tool_use block; it used to be dropped
	// whenever the message also carried a thinking block.
	assert.Equal(t, "tool_use", blocks[1].Type)
	assertJSONEqual(t, `{"type":"ephemeral"}`, blocks[1].CacheControl)
}
