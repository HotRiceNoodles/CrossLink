package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/translator"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The usage row's first_token_ms is where the dashboards, DataLens and the
// resilience matrix read the time to first token from. The chat and messages
// streams recorded it; /v1/responses recorded none, on either lane — every
// Responses request counted as "no first token".

const ttftHold = 80 * time.Millisecond

// afterPause is a stream that sends its opening bytes at once, then holds the
// rest for a while — an upstream that opens the stream promptly and takes
// time to write.
type afterPause struct {
	head  string    // sent at once
	r     io.Reader // sent after the pause
	pause time.Duration
	stage int
}

func (a *afterPause) Read(p []byte) (int, error) {
	if a.stage == 0 && a.head != "" {
		a.stage = 1
		return strings.NewReader(a.head).Read(p)
	}
	if a.stage < 2 {
		a.stage = 2
		time.Sleep(a.pause)
	}
	return a.r.Read(p)
}

const ttftCompleted = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}}`

// A passthrough stream is timed from the first thing the model wrote —
// text, reasoning, a tool call's name — not from the bookkeeping events
// ahead of it.
func TestResponses3AStream_TTFTIsRecorded(t *testing.T) {
	// The stream opens at once: these events reach the gateway, and the
	// client, immediately — and none of them is a token.
	const opening = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","output":[]}}` + "\n\n" +
		"data: " + `{"type":"response.in_progress","response":{"id":"resp_1","output":[]}}` + "\n\n"
	for _, tc := range []struct {
		name  string
		first string // the first event that carries something the model wrote
	}{
		{"reply text", "event: response.content_part.added\ndata: " + `{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}` + "\n\n" +
			"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}` + "\n\n"},
		{"reasoning, ahead of the reply", "event: response.output_item.added\ndata: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}` + "\n\n" +
			"event: response.reasoning_summary_text.delta\ndata: " + `{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"thinking"}` + "\n\n"},
		{"a tool call's name, with no arguments at all", "event: response.output_item.added\ndata: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}` + "\n\n" +
			"event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}` + "\n\n"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			up := &responsesScriptedProvider{name: "raw"}
			up.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
				return io.NopCloser(&afterPause{head: opening, r: strings.NewReader(tc.first + ttftCompleted + "\n\n"), pause: ttftHold}), http.StatusOK, nil, nil
			}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})

			w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
			rows := f.row(t, 1)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].FirstTokenMs, "the stream's first token is timed")
			assert.GreaterOrEqual(t, *rows[0].FirstTokenMs, 40, "the clock starts with the model's first writing, which the upstream held for %v — not with the stream opening, which came at once", ttftHold)
			assert.LessOrEqual(t, *rows[0].FirstTokenMs, rows[0].LatencyMs, "the first token cannot arrive after the stream ended")
		})
	}
}

// responsesSlowStartStream is a translated upstream that holds its first
// chunk for a while.
type responsesSlowStartStream struct {
	name  string
	first domain.OpenAIChunkDelta
}

func (p *responsesSlowStartStream) Name() string { return p.name }

func (p *responsesSlowStartStream) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (p *responsesSlowStartStream) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	go func() {
		time.Sleep(ttftHold)
		stop := "stop"
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: p.first}}}}
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, FinishReason: &stop}},
			Usage: &domain.OpenAIChunkUsage{PromptTokens: 3, CompletionTokens: 1}}}
		ch <- domain.SSEChunk{Done: true}
		close(ch)
	}()
	return ch, nil
}

// The translated lane reads its first token by the chat stream's own rule:
// reply text, reasoning, a tool call's name or arguments.
func TestResponses3BStream_TTFTIsRecorded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first domain.OpenAIChunkDelta
	}{
		{"reply text", domain.OpenAIChunkDelta{Content: "ok"}},
		{"reasoning, with no reply text", domain.OpenAIChunkDelta{ReasoningContent: "thinking"}},
		{"a tool call's name", domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{Index: 0, ID: "call_1", Type: "function", Function: domain.OpenAIChunkFunctionCall{Name: "get_weather"}}}}},
		{"a tool call's arguments", domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{Index: 0, Function: domain.OpenAIChunkFunctionCall{Arguments: `{"city":`}}}}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			up := &responsesSlowStartStream{name: "slow-start", first: tc.first}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1})

			w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
			rows := f.row(t, 1)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].FirstTokenMs, "the stream's first token is timed")
			assert.GreaterOrEqual(t, *rows[0].FirstTokenMs, 40, "the upstream held its first chunk for %v", ttftHold)
			assert.LessOrEqual(t, *rows[0].FirstTokenMs, rows[0].LatencyMs)
		})
	}
}

// A whole answer has no first token — on this endpoint as on chat and
// messages, which leave the column empty for non-stream requests.
func TestResponses_NonStreamCarriesNoFirstToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}`}}}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: raw.name, prov: raw, weight: 1, extra: passthrough},
		responsesRouteSpec{name: "slow-start", prov: &responsesSlowStartStream{name: "slow-start"}, weight: 1},
	)
	w := f.postBody(t, `{"model":"test-model","input":"hello"}`)
	rows := f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].FirstTokenMs)

	f = newResponsesRefusalFixture(t, responsesRouteSpec{name: "slow-start", prov: &responsesSlowStartStream{name: "slow-start"}, weight: 1})
	w = f.postBody(t, `{"model":"test-model","input":"hello"}`)
	rows = f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].FirstTokenMs, "the translated lane likewise")
}

// The first-token rule is the translator's (ResponsesEventWrote) — the admin
// playground's streams read it too. What the stream gate reads as the model's
// writing is extractGateLeaves, and the rule was those leaves: the two must
// not read an event differently, or a first token is timed that is not the
// model's, or the model's is missed.
func TestResponsesFirstTokenRule_ReadsWhatTheGateReads(t *testing.T) {
	t.Parallel()
	type event struct{ typ, payload string }
	var events []event
	// Every event the gate names, carrying its text and then carrying nothing.
	for typ := range responsesTextDelta {
		events = append(events, event{typ, `{"delta":"x"}`}, event{typ, `{"delta":""}`})
	}
	for typ := range responsesArgumentsDelta {
		events = append(events, event{typ, `{"delta":"{"}`}, event{typ, `{"delta":""}`})
	}
	for typ, field := range responsesDoneTextField {
		events = append(events, event{typ, fmt.Sprintf(`{%q:"x"}`, field)}, event{typ, fmt.Sprintf(`{%q:""}`, field)})
	}
	events = append(events,
		event{"response.function_call_arguments.done", `{"arguments":"{}"}`},
		event{"response.mcp_call_arguments.done", `{"arguments":""}`},
		event{"response.content_part.done", `{"part":{"type":"output_text","text":"ok"}}`},
		event{"response.content_part.done", `{"part":{"type":"refusal","refusal":"no"}}`},
		event{"response.content_part.done", `{"part":{"type":"output_text","text":""}}`},
		event{"response.reasoning_summary_part.done", `{"part":{"type":"summary_text","text":"plan"}}`},
		event{"response.output_item.done", `{"item":{"type":"message","content":[{"type":"output_text","text":"ok"}]}}`},
		event{"response.output_item.done", `{"item":{"type":"message","content":[{"type":"output_text","text":""}]}}`},
		event{"response.output_item.done", `{"item":{"content":[{"type":"output_text","text":"no type"}]}}`},
		event{"response.output_item.done", `{"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]}}`},
		event{"response.output_item.done", `{"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"raw"}]}}`},
		event{"response.output_item.done", `{"item":{"type":"function_call","name":"get_weather","arguments":"{}"}}`},
		event{"response.output_item.done", `{"item":{"type":"function_call","name":"get_weather","arguments":""}}`},
		event{"response.output_item.done", `{"item":{"type":"custom_tool_call","input":"ls"}}`},
		event{"response.output_item.done", `{"item":{"type":"code_interpreter_call","code":"print(1)"}}`},
		event{"response.output_item.done", `{"item":{"type":"web_search_call","action":{"query":"weather"}}}`},
		event{"response.output_item.done", `{"item":{"type":"file_search_call","queries":["weather"]}}`},
		event{"response.output_item.done", `{"item":{"type":"web_search_call","status":"completed"}}`},
		event{"response.completed", `{"response":{"output":[{"type":"reasoning","summary":[]},{"type":"message","content":[{"type":"output_text","text":"Hello"}]}]}}`},
		event{"response.completed", `{"response":{"output":[{"type":"message","content":[]}]}}`},
		event{"response.incomplete", `{"response":{"output":[]}}`},
		event{"response.failed", `{"response":{"error":{"code":"server_error"}}}`},
		event{"response.output_item.added", `{"item":{"type":"function_call","id":"fc","name":"get_weather","arguments":""}}`},
		event{"response.output_item.added", `{"item":{"type":"custom_tool_call","id":"ct","name":"bash","input":""}}`},
		event{"response.output_item.added", `{"item":{"type":"mcp_call","id":"mc","name":"search","arguments":""}}`},
		event{"response.output_item.added", `{"item":{"type":"function_call","id":"fc","name":""}}`},
		event{"response.output_item.added", `{"item":{"type":"web_search_call","id":"ws"}}`},
		event{"response.output_item.added", `{"item":{"type":"message","content":[{"type":"output_text","text":"early"}]}}`},
		event{"response.created", `{"response":{"id":"r","output":[]}}`},
		event{"response.in_progress", `{"response":{"id":"r","output":[]}}`},
		event{"response.content_part.added", `{"part":{"type":"output_text","text":""}}`},
		event{"response.output_text.delta", `{broken`},
		event{"response.output_text.delta", `{"delta":123}`},
		event{"response.output_item.done", `{"item":not-json}`},
		event{"response.output_item.done", `{broken`},
	)
	for _, ev := range events {
		ev := ev
		t.Run(ev.typ+" "+ev.payload, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, gateReadsWriting(ev.typ, []byte(ev.payload)), translator.ResponsesEventWrote(ev.typ, []byte(ev.payload)))
		})
	}
}

// gateReadsWriting is the rule as the gate states it: what extractGateLeaves
// reads as the model's text, or a call item being added with the name the
// model chose.
func gateReadsWriting(typ string, payload []byte) bool {
	for _, leaf := range extractGateLeaves(typ, payload) {
		if leaf.text != "" {
			return true
		}
	}
	if typ != "response.output_item.added" {
		return false
	}
	var ev struct {
		Item struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"item"`
	}
	if json.Unmarshal(payload, &ev) != nil || ev.Item.Name == "" {
		return false
	}
	switch ev.Item.Type {
	case "function_call", "custom_tool_call", "mcp_call":
		return true
	}
	return false
}

// The first token is timed once: what the model writes afterwards does not
// move it.
func TestResponsesFirstToken_IsNotedOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	peek := &responsesStreamPeek{}

	noteResponsesDataEvent(c, []byte(`{"type":"response.created","response":{"id":"r"}}`), nil, "raw", peek)
	_, noted := c.Get(responsesFirstTokenKey)
	assert.False(t, noted, "the stream opening is no token")
	noteResponsesDataEvent(c, []byte(`{"type":"response.output_text.delta","delta":"a"}`), nil, "raw", peek)
	first, noted := c.Get(responsesFirstTokenKey)
	require.True(t, noted)
	time.Sleep(15 * time.Millisecond)
	noteResponsesDataEvent(c, []byte(`{"type":"response.output_text.delta","delta":"b"}`), nil, "raw", peek)
	again, _ := c.Get(responsesFirstTokenKey)
	assert.Equal(t, first, again)
}

// The guarded relay notes the first token on the same events as the plain
// one, in either guardrail mode. Under a strict guardrail the client receives
// the stream only at its end; the time noted is still the upstream's.
func TestResponsesStreamGate_NotesTheFirstToken(t *testing.T) {
	const sse = rawOpening +
		"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"i1","delta":"a"}` + "\n\n" +
		rawDone
	for _, mode := range []string{"window", "strict"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			c, _ := newRelayContext(t)
			gate := newResponsesStreamGate(responsesGuardrails(t, mode, true), "", 1, 1, 1)
			require.NoError(t, streamRawGuarded(c, strings.NewReader(sse), nil, "synthetic", gate))
			_, noted := c.Get(responsesFirstTokenKey)
			assert.True(t, noted, "the first token is noted")
		})
	}
	// The stream opening alone is not a token.
	c, _ := newRelayContext(t)
	require.NoError(t, streamRawWithPeek(c, strings.NewReader(rawOpening+rawDone), nil, "synthetic"))
	_, noted := c.Get(responsesFirstTokenKey)
	assert.False(t, noted)
}
