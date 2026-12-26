package translator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Three ways an answer came back empty or a request came back refused, none of
// them the client's doing:
//   - a refusal the model wrote as a field of its own was dropped by every
//     lane that translates (the chat route could not even read it);
//   - text the model wrote after a tool call was dropped by the messages
//     stream;
//   - a tool declared without parameters went to the Messages API with
//     "input_schema": null, and the request failed with a 400.

const refusalText = "I cannot help with that."

func TestOpenAIToAnthropic_RefusalIsTheAnswer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, finish, stop string }{
		{"the upstream flags the turn as filtered", "content_filter", "refusal"},
		{"the upstream states the refusal and stops", "stop", "end_turn"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
				Message:      domain.OpenAIMessage{Role: "assistant", Content: nil, Refusal: refusalText},
				FinishReason: tc.finish,
			}}}
			out, err := OpenAIToAnthropic(resp, "m")
			require.NoError(t, err)

			require.Len(t, out.Content, 1)
			assert.Equal(t, "text", out.Content[0].Type)
			assert.Equal(t, refusalText, out.Content[0].Text, "Anthropic has no refusal block: the text is the answer")
			assert.Equal(t, tc.stop, out.StopReason)
			// And on the wire the block carries its text — it used to go out as {"type":"text"}.
			wire, err := json.Marshal(out)
			require.NoError(t, err)
			assert.Contains(t, string(wire), `{"type":"text","text":"`+refusalText+`"}`)
		})
	}
}

// A refusal replayed from the history (the chat route now passes it on, so
// clients send it back) is the assistant turn's text there too.
func TestOpenAIToAnthropicRequest_ReplaysARefusalAsText(t *testing.T) {
	t.Parallel()

	req := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{
		{Role: "user", Content: "do it"},
		{Role: "assistant", Content: nil, Refusal: refusalText},
		{Role: "user", Content: "ok"},
	}}
	out, err := OpenAIToAnthropicRequest(req)
	require.NoError(t, err)

	msgs := out.Messages
	require.Len(t, msgs, 3)
	assert.Equal(t, "assistant", msgs[1].Role)
	assert.JSONEq(t, `[{"type":"text","text":"`+refusalText+`"}]`, string(msgs[1].Content))
}

func TestOpenAIToAnthropicRequest_ToolWithoutParametersHasAnEmptySchema(t *testing.T) {
	t.Parallel()

	withSchema := `{"type":"object","properties":{"city":{"type":"string"}}}`
	req := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Tools = []domain.OpenAITool{
		{Type: "function", Function: domain.OpenAIFunctionDef{Name: "get_time", Description: "tells the time"}},
		{Type: "function", Function: domain.OpenAIFunctionDef{Name: "null_params", Parameters: json.RawMessage(` null `)}},
		{Type: "function", Function: domain.OpenAIFunctionDef{Name: "weather", Parameters: json.RawMessage(withSchema)}},
	}

	out, err := OpenAIToAnthropicRequest(req)
	require.NoError(t, err)

	var tools []domain.AnthropicTool
	require.NoError(t, json.Unmarshal(out.Tools, &tools))
	require.Len(t, tools, 3)
	for _, i := range []int{0, 1} {
		assert.JSONEq(t, `{"type":"object","properties":{}}`, string(tools[i].InputSchema),
			"tool %d has no parameters: it needs an object, not null", i)
	}
	assert.Equal(t, "get_time", tools[0].Name)
	assert.Equal(t, "tells the time", tools[0].Description)
	assert.JSONEq(t, withSchema, string(tools[2].InputSchema), "a tool with parameters keeps them")
	wire, err := json.Marshal(tools)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), `"input_schema":null`, `"input_schema": null is what the Messages API refuses`)
}

// streamBlocks assembles what a client would read from a message stream: for
// each content block index, its type, its text and whether it is closed — and
// fails the test on a stream a client could not parse (a delta outside its
// block, a block never closed, an index opened twice).
type streamBlock struct {
	opened bool
	closed bool
	kind   string
	text   strings.Builder
}

func assembleStream(t *testing.T, events []domain.SSEEvent) map[int]*streamBlock {
	t.Helper()
	blocks := map[int]*streamBlock{}
	for _, ev := range events {
		var v struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			// content_block_start
			ContentBlock struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				Input any    `json:"input"`
			} `json:"content_block"`
			// content_block_delta
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		require.NoError(t, json.Unmarshal(ev.Data, &v), "event %s: %s", ev.Event, ev.Data)
		b, ok := blocks[v.Index]
		switch v.Type {
		case "content_block_start":
			require.False(t, ok, "index %d opened twice", v.Index)
			blocks[v.Index] = &streamBlock{opened: true, kind: v.ContentBlock.Type}
		case "content_block_delta":
			require.True(t, ok && b.opened && !b.closed, "a delta for index %d outside its open block: %s", v.Index, ev.Data)
			if v.Delta.Type == "text_delta" {
				b.text.WriteString(v.Delta.Text)
			} else {
				b.text.WriteString(v.Delta.PartialJSON)
			}
		case "content_block_stop":
			require.True(t, ok && b.opened && !b.closed, "index %d stopped outside its open block", v.Index)
			b.closed = true
		case "message_start", "message_delta", "message_stop", "error":
		default:
			t.Fatalf("unexpected event %s", ev.Event)
		}
	}
	return blocks
}

func requireClosedBlocks(t *testing.T, blocks map[int]*streamBlock) {
	t.Helper()
	for i, b := range blocks {
		require.True(t, b.opened && b.closed, "block %d is not closed", i)
	}
}

func TestStreamTranslator_RefusalIsStreamedAsText(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_r", "m", 9)
	var events []domain.SSEEvent
	for _, s := range []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":"I cannot "},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"refusal":"help with that."},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":30,"completion_tokens":12,"total_tokens":42}}`,
	} {
		events = append(events, st.TranslateChunk(chunk(s))...)
	}
	events = append(events, st.TranslateChunk(doneChunk())...)

	assert.Equal(t, []string{
		"message_start", "content_block_start", "content_block_delta", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop",
	}, eventTypes(events))
	blocks := assembleStream(t, events)
	require.Len(t, blocks, 1)
	assert.Equal(t, "text", blocks[0].kind)
	assert.Equal(t, refusalText, blocks[0].text.String(), "the refusal is the turn's text")
	assert.Contains(t, string(events[5].Data), `"stop_reason":"refusal"`)
}

// The shape the audit reproduced: the model says something, calls a tool, and
// says something after it. The text after the call was dropped.
func TestStreamTranslator_TextAfterAToolCallIsKept(t *testing.T) {
	t.Parallel()

	const before, after = "I will check the weather. ", " Let me know if you need more."
	st := NewStreamTranslator("msg_t", "m", 9)
	var events []domain.SSEEvent
	for _, s := range []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"` + before + `"},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		// Text while the tool block is open, then more of the tool's arguments.
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"` + after + `"},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Osaka\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":20,"completion_tokens":14,"total_tokens":34}}`,
	} {
		events = append(events, st.TranslateChunk(chunk(s))...)
	}
	events = append(events, st.TranslateChunk(doneChunk())...)

	assert.Equal(t, []string{
		"message_start",
		"content_block_start", "content_block_delta", // the text before the call
		"content_block_stop", "content_block_start", "content_block_delta", "content_block_delta", // the tool call, opened and closed around its arguments
		"content_block_stop", "content_block_start", "content_block_delta", "content_block_stop", // the text after it, once the tool block is closed
		"message_delta", "message_stop",
	}, eventTypes(events))

	blocks := assembleStream(t, events)
	requireClosedBlocks(t, blocks)
	require.Len(t, blocks, 3)
	assert.Equal(t, "text", blocks[0].kind)
	assert.Equal(t, before, blocks[0].text.String())
	assert.Equal(t, "tool_use", blocks[1].kind)
	assert.Equal(t, `{"city":"Osaka"}`, blocks[1].text.String(), "the tool's arguments arrive whole: its block was not closed to let text through")
	assert.Equal(t, "text", blocks[2].kind)
	assert.Equal(t, after, blocks[2].text.String(), "the text after the tool call is the client's too")
	assert.Equal(t, "tool_use", st.finishStopReason("tool_calls"))
}

// The same stream cut by the upstream after the text: the tool block closes,
// the text goes out, and the client is told the stream broke off.
func TestStreamTranslator_TextAfterAToolCallSurvivesACut(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_c", "m", 9)
	var events []domain.SSEEvent
	for _, s := range []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":" Let me know."},"finish_reason":null}]}`,
	} {
		events = append(events, st.TranslateChunk(chunk(s))...)
	}
	events = append(events, st.OnProviderDisconnect(false)...)

	blocks := assembleStream(t, events)
	requireClosedBlocks(t, blocks)
	require.Len(t, blocks, 2)
	assert.Equal(t, "tool_use", blocks[0].kind)
	assert.Equal(t, "text", blocks[1].kind)
	assert.Equal(t, " Let me know.", blocks[1].text.String())
	assert.Equal(t, []string{"error", "message_stop"}, eventTypes(events[len(events)-2:]))
}

func TestOpenAIToResponses_RefusalAndEmptyAnswers(t *testing.T) {
	t.Parallel()

	refused := OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		Message: domain.OpenAIMessage{Role: "assistant", Content: nil, Refusal: refusalText}, FinishReason: "content_filter",
	}}}, "m")
	assert.Equal(t, "incomplete", refused.Status)
	require.Len(t, refused.Output, 1)
	assert.Equal(t, "message", refused.Output[0].Type)
	require.Len(t, refused.Output[0].Content, 1)
	wire, err := json.Marshal(refused)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"content":[{"type":"refusal","refusal":"`+refusalText+`"}]`,
		"a refusal is a part of its own on this wire; it was dropped with the whole message")

	nothing := OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		Message: domain.OpenAIMessage{Role: "assistant"}, FinishReason: "content_filter",
	}}}, "m")
	assert.Equal(t, "incomplete", nothing.Status)
	wire, err = json.Marshal(nothing)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"output":[]`, "an answer with nothing in it is an empty list, not null")
}

func TestResponsesStreamBuilder_RefusalLifecycle(t *testing.T) {
	t.Parallel()

	b := NewResponsesStreamBuilder("resp_r", "m")
	var events []domain.ResponsesEvent
	events = append(events, b.Start()...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":"I cannot "}}]}`).Chunk)...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"refusal":"help with that."},"finish_reason":"content_filter"}]}`).Chunk)...)
	// The terminal event is built from the finish reason the caller hands on;
	// how a refusal is flagged is its own test (TestResponsesStreamBuilder_Incomplete).
	events = append(events, b.Finish(domain.OpenAIUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}, "stop", "m")...)

	types := make([]string, len(events))
	for i, ev := range events {
		types[i] = ev.Type
	}
	assert.Equal(t, []string{
		"response.created",
		"response.output_item.added", "response.content_part.added",
		"response.refusal.delta",
		"response.refusal.delta",
		"response.refusal.done", "response.content_part.done", "response.output_item.done",
		"response.completed",
	}, types)

	// Every payload goes through JSON before it is read, as a client would.
	payload := func(i int) map[string]any {
		t.Helper()
		wire, err := json.Marshal(events[i].Payload)
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(wire, &m))
		return m
	}
	assert.Equal(t, float64(0), payload(2)["content_index"])
	assert.Equal(t, map[string]any{"type": "refusal", "refusal": ""}, payload(2)["part"])
	assert.Equal(t, "I cannot ", payload(3)["delta"])
	assert.Equal(t, "help with that.", payload(4)["delta"])
	assert.Equal(t, refusalText, payload(5)["refusal"])
	assert.Equal(t, map[string]any{"type": "refusal", "refusal": refusalText}, payload(6)["part"])
	item := payload(7)["item"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"type": "refusal", "refusal": refusalText}}, item["content"])

	completed := payload(8)["response"].(map[string]any)
	assert.Equal(t, "completed", completed["status"])
	assert.Equal(t, []any{map[string]any{
		"type": "message", "id": item["id"], "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "refusal", "refusal": refusalText}},
	}}, completed["output"])
}

func TestStreamTranslator_OutputEstimateCountsARefusal(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_e", "m", 9)
	st.TranslateChunk(chunk(`{"choices":[{"index":0,"delta":{"refusal":"` + strings.Repeat("no ", 12) + `"}}]}`))
	assert.Equal(t, token.Estimate(strings.Repeat("no ", 12)), st.OutputTokens(), "a refusal is output")
}
