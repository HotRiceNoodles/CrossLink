package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wire round-trips an event payload through JSON, as a client reads it.
func wire(t *testing.T, ev domain.ResponsesEvent) map[string]any {
	t.Helper()
	raw, err := json.Marshal(ev.Payload)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

// An answer cut by max_output_tokens or by the content filter ends the stream
// with response.incomplete, and the response says why. Both used to go out as
// response.completed — the event a client reads as "the whole answer".
func TestResponsesStreamBuilder_Incomplete(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{"length": "max_output_tokens", "content_filter": "content_filter"} {
		b := NewResponsesStreamBuilder("resp_i", "m")
		events := b.Next(chunk(`{"choices":[{"index":0,"delta":{"content":"cut of"}}]}`).Chunk)
		events = append(events, b.Finish(domain.OpenAIUsage{}, reason, "m")...)
		require.NotEmpty(t, events)

		last := events[len(events)-1]
		assert.Equal(t, "response.incomplete", last.Type, reason)
		payload := wire(t, last)
		assert.Equal(t, "response.incomplete", payload["type"])
		response := payload["response"].(map[string]any)
		assert.Equal(t, "incomplete", response["status"])
		assert.Equal(t, map[string]any{"reason": want}, response["incomplete_details"])
	}

	b := NewResponsesStreamBuilder("resp_c", "m")
	events := b.Finish(domain.OpenAIUsage{}, "stop", "m")
	require.Len(t, events, 1)
	assert.Equal(t, "response.completed", events[0].Type)
	response := wire(t, events[0])["response"].(map[string]any)
	assert.Equal(t, "completed", response["status"])
	_, hasDetails := response["incomplete_details"]
	assert.False(t, hasDetails, "a complete answer carries no incomplete_details")
}

func TestOpenAIToResponses_IncompleteDetails(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{"length": "max_output_tokens", "content_filter": "content_filter"} {
		out := OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
			FinishReason: reason, Message: domain.OpenAIMessage{Content: "cut of"},
		}}}, "m")
		require.NotNil(t, out.IncompleteDetails, reason)
		assert.Equal(t, want, out.IncompleteDetails.Reason)
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"incomplete_details":{"reason":"`+want+`"}`)
	}
	out := OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		FinishReason: "stop", Message: domain.OpenAIMessage{Content: "whole"},
	}}}, "m")
	assert.Nil(t, out.IncompleteDetails)
	assert.Equal(t, "completed", out.Status)
}

// The model's reasoning reaches the client: a reasoning item whose summary it
// is, before the reply it precedes.
func TestResponsesStreamBuilder_Reasoning(t *testing.T) {
	t.Parallel()
	b := NewResponsesStreamBuilder("resp_r", "m")
	var events []domain.ResponsesEvent
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"reasoning_content":"think "}}]}`).Chunk)...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"reasoning_content":"hard"}}]}`).Chunk)...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`).Chunk)...)
	events = append(events, b.Finish(domain.OpenAIUsage{}, "stop", "m")...)

	types := make([]string, len(events))
	indices := make([]float64, 0, len(events))
	for i, ev := range events {
		types[i] = ev.Type
		if v, ok := wire(t, ev)["output_index"]; ok {
			indices = append(indices, v.(float64))
		}
	}
	assert.Equal(t, []string{
		"response.output_item.added", "response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.delta",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.output_item.done",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.completed",
	}, types)

	added := wire(t, events[0])
	assert.Equal(t, "reasoning", added["item"].(map[string]any)["type"])
	reasoningID := added["item"].(map[string]any)["id"]
	assert.Equal(t, []any{}, added["item"].(map[string]any)["summary"])
	assert.Equal(t, "think ", wire(t, events[2])["delta"])
	assert.Equal(t, reasoningID, wire(t, events[2])["item_id"])

	done := wire(t, events[7])
	assert.Equal(t, "think hard", done["text"])
	item := wire(t, events[9])["item"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"type": "summary_text", "text": "think hard"}}, item["summary"])
	assert.Equal(t, reasoningID, item["id"])

	response := wire(t, events[13])["response"].(map[string]any)
	output := response["output"].([]any)
	require.Len(t, output, 2)
	assert.Equal(t, "reasoning", output[0].(map[string]any)["type"], "the reasoning comes first, as the model produced it")
	assert.Equal(t, "message", output[1].(map[string]any)["type"])
	assert.Equal(t, []float64{0, 0, 0, 0, 1, 1, 1, 0, 0, 0, 1, 1, 1}, indices)
}

func TestOpenAIToResponses_Reasoning(t *testing.T) {
	t.Parallel()
	out := OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		FinishReason: "stop",
		Message:      domain.OpenAIMessage{Content: "answer", ReasoningContent: "think"},
	}}}, "m")
	require.Len(t, out.Output, 2)
	assert.Equal(t, "reasoning", out.Output[0].Type)
	assert.Equal(t, []domain.ResponsesContentPart{{Type: "summary_text", Text: "think"}}, out.Output[0].Summary)
	assert.Equal(t, "message", out.Output[1].Type)

	// The same text under its other wire name.
	out = OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		Message: domain.OpenAIMessage{Content: "answer", Reasoning: "think"},
	}}}, "m")
	require.Len(t, out.Output, 2)
	assert.Equal(t, "reasoning", out.Output[0].Type)

	// No reasoning, no item.
	out = OpenAIToResponses(&domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		Message: domain.OpenAIMessage{Content: "answer"},
	}}}, "m")
	require.Len(t, out.Output, 1)
	assert.Equal(t, "message", out.Output[0].Type)
}

// Every item's output_index is its own. The message item used to be forced
// into index 0 whenever it opened: a tool call ahead of the first text already
// had it.
func TestResponsesStreamBuilder_OutputIndicesAreUnique(t *testing.T) {
	t.Parallel()
	b := NewResponsesStreamBuilder("resp_x", "m")
	var events []domain.ResponsesEvent
	// A tool call first, then a second one, then text.
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`).Chunk)...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"get_time","arguments":""}}]}}]}`).Chunk)...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"content":"calling two tools"}}]}`).Chunk)...)
	events = append(events, b.Next(chunk(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_3","type":"function","function":{"name":"get_news","arguments":"{}"}}]}}]}`).Chunk)...)
	events = append(events, b.Finish(domain.OpenAIUsage{}, "tool_calls", "m")...)

	itemIndex := map[string]float64{}
	for _, ev := range events {
		p := wire(t, ev)
		switch ev.Type {
		case "response.output_item.added":
			item := p["item"].(map[string]any)
			itemIndex[item["id"].(string)] = p["output_index"].(float64)
		case "response.output_item.done":
			itemIndex[p["item"].(map[string]any)["id"].(string)] = p["output_index"].(float64)
		}
	}
	require.Len(t, itemIndex, 4, "two tool calls, text, a third tool call: four items")
	seen := map[float64]bool{}
	for id, idx := range itemIndex {
		assert.False(t, seen[idx], "item %s shares output_index %v", id, idx)
		seen[idx] = true
	}

	last := events[len(events)-1]
	output := wire(t, last)["response"].(map[string]any)["output"].([]any)
	require.Len(t, output, 4)
	kinds := make([]string, 0, 4)
	for _, it := range output {
		kinds = append(kinds, it.(map[string]any)["type"].(string))
	}
	assert.Equal(t, []string{"function_call", "function_call", "message", "function_call"}, kinds,
		"the output array follows the indices: the order the model produced the items in")
}

// text.format is the chat wire's response_format; an image's detail rides
// beside its URL. Neither was read.
func TestResponsesToOpenAI_FormatAndImageDetail(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)
	for _, tc := range []struct {
		name, text, want string
	}{
		{"json schema", `{"format":{"type":"json_schema","name":"person","strict":true,"schema":` + string(schema) + `}}`,
			`{"type":"json_schema","json_schema":{"name":"person","schema":` + string(schema) + `,"strict":true}}`},
		{"json schema without a name or strict flag", `{"format":{"type":"json_schema","schema":` + string(schema) + `}}`,
			`{"type":"json_schema","json_schema":{"name":"response","schema":` + string(schema) + `,"strict":false}}`},
		{"json object", `{"format":{"type":"json_object"}}`, `{"type":"json_object"}`},
		{"plain text", `{"format":{"type":"text"}}`, ``},
		{"a grammar", `{"format":{"type":"grammar","grammar":"root ::= ..."}}`, ``},
		{"a schema that is not an object", `{"format":{"type":"json_schema","schema":"not an object"}}`, ``},
		{"a json schema type with no schema", `{"format":{"type":"json_schema","name":"x"}}`, ``},
		{"no format at all", `{"verbosity":"medium"}`, ``},
	} {
		req := &domain.ResponsesRequest{Model: "m", Input: json.RawMessage(`"hi"`), Text: json.RawMessage(tc.text)}
		out, err := ResponsesToOpenAI(req)
		require.NoError(t, err, tc.name)
		if tc.want == "" {
			assert.Nil(t, out.ResponseFormat, tc.name)
			continue
		}
		assert.JSONEq(t, tc.want, string(out.ResponseFormat), tc.name)
	}

	req := &domain.ResponsesRequest{Model: "m", Input: json.RawMessage(`[{"role":"user","content":[
		{"type":"input_text","text":"what is it?"},
		{"type":"input_image","image_url":"https://example.test/a.png","detail":"high"},
		{"type":"input_image","image_url":"https://example.test/b.png"}]}]`)}
	out, err := ResponsesToOpenAI(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	parts := out.Messages[0].Content.([]any)
	require.Len(t, parts, 3)
	assert.Equal(t, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/a.png", "detail": "high"}}, parts[1])
	assert.Equal(t, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/b.png"}}, parts[2], "no detail given: none is invented")
}
