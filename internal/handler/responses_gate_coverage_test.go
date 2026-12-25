package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// What the model wrote is what the response check reads. The Responses API
// spells the model's writing in more events and fields than chat has: the
// summary and the raw text of a reasoning item, refusals, the input of a
// custom tool, the interpreter's code, the action of a hosted tool. Each of
// them used to pass the stream guardrail unread.

func responsesLeafTexts(typ, payload string) []string {
	var out []string
	for _, leaf := range extractGateLeaves(typ, []byte(payload)) {
		out = append(out, leaf.text)
	}
	return out
}

func TestResponsesItemLeaves_WhatTheModelWrote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		item  string
		texts []string
	}{
		{"output text, then the refusal of the same message",
			`{"type":"message","content":[{"type":"output_text","text":"hello"},{"type":"refusal","refusal":"I can't help with that"}]}`,
			[]string{"hello", "I can't help with that"}},
		{"a reasoning item's summary, then its raw text",
			`{"type":"reasoning","summary":[{"type":"summary_text","text":"in short"}],"content":[{"type":"reasoning_text","text":"at length"}]}`,
			[]string{"in short", "at length"}},
		{"function arguments, decoded",
			`{"type":"function_call","arguments":"{\"q\":\"caf\u00e9\"}"}`,
			[]string{`{"q":"café"}`}},
		{"MCP arguments; the tool's answer is not the model's",
			`{"type":"mcp_call","arguments":"{\"tool\":\"x\"}","output":"the answer"}`,
			[]string{`{"tool":"x"}`}},
		{"a custom tool's input",
			`{"type":"custom_tool_call","input":"*** Begin Patch"}`,
			[]string{"*** Begin Patch"}},
		{"the interpreter's code; its output is not the model's",
			`{"type":"code_interpreter_call","code":"print(1)","outputs":[{"type":"stdout","logs":"1"}]}`,
			[]string{"print(1)"}},
		{"a hosted tool's action",
			`{"type":"local_shell_call","action":{"type":"exec","command":["echo","hi"]},"output":"hi"}`,
			[]string{`{"command":["echo","hi"],"type":"exec"}`}},
		{"a web search's query",
			`{"type":"web_search_call","action":{"type":"search","query":"weather"}}`,
			[]string{`{"query":"weather","type":"search"}`}},
		{"an image is no text",
			`{"type":"image_generation_call","result":"iVBORw0KGgo="}`,
			nil},
		{"a tool's answer alone",
			`{"type":"function_call_output","output":"done"}`,
			nil},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var texts []string
			for _, leaf := range responsesItemLeaves(json.RawMessage(tc.item)) {
				texts = append(texts, leaf.text)
			}
			assert.Equal(t, tc.texts, texts)
		})
	}
}

// Every event of the Responses stream that carries model-written text yields
// its leaf: the deltas, the done events, and the terminal events that repeat
// the complete output.
func TestExtractGateLeaves_CoversResponsesEvents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typ, payload string }{
		{"response.output_text.delta", `{"delta":"X","item_id":"i"}`},
		{"response.reasoning_text.delta", `{"delta":"X","item_id":"i"}`},
		{"response.reasoning_summary_text.delta", `{"delta":"X","item_id":"i"}`},
		{"response.refusal.delta", `{"delta":"X","item_id":"i"}`},
		{"response.custom_tool_call_input.delta", `{"delta":"X","item_id":"i"}`},
		{"response.code_interpreter_call_code.delta", `{"delta":"X","item_id":"i"}`},
		{"response.function_call_arguments.delta", `{"delta":"{\"a\":\"X\"}","item_id":"i"}`},
		{"response.mcp_call_arguments.delta", `{"delta":"{\"a\":\"X\"}","item_id":"i"}`},
		{"response.output_text.done", `{"text":"X"}`},
		{"response.reasoning_text.done", `{"text":"X"}`},
		{"response.reasoning_summary_text.done", `{"text":"X"}`},
		{"response.refusal.done", `{"refusal":"X"}`},
		{"response.custom_tool_call_input.done", `{"input":"X"}`},
		{"response.code_interpreter_call_code.done", `{"code":"X"}`},
		{"response.function_call_arguments.done", `{"arguments":"{\"a\":\"X\"}"}`},
		{"response.mcp_call_arguments.done", `{"arguments":"{\"a\":\"X\"}"}`},
		{"response.content_part.done", `{"part":{"type":"output_text","text":"X"}}`},
		{"response.reasoning_summary_part.done", `{"part":{"type":"summary_text","text":"X"}}`},
		{"response.output_item.done", `{"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"X"}]}}`},
		{"response.output_item.done", `{"item":{"type":"message","content":[{"type":"refusal","refusal":"X"}]}}`},
		{"response.output_item.done", `{"item":{"type":"computer_call","action":{"type":"type","text":"X"}}}`},
		{"response.completed", `{"response":{"output":[{"type":"message","content":[{"type":"output_text","text":"X"}]}]}}`},
		{"response.incomplete", `{"response":{"output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"X"}]}]}}`},
		{"response.failed", `{"response":{"output":[{"type":"custom_tool_call","input":"X"}]}}`},
	} {
		tc := tc
		t.Run(tc.typ, func(t *testing.T) {
			t.Parallel()
			texts := responsesLeafTexts(tc.typ, tc.payload)
			require.Len(t, texts, 1, "the event's text is read")
			assert.Contains(t, texts[0], "X")
		})
	}
	// Events that carry no text of the model's yield nothing.
	for _, typ := range []string{"response.created", "response.output_item.added", "response.web_search_call.searching", "response.output_text.annotation.added"} {
		assert.Empty(t, responsesLeafTexts(typ, `{"delta":"","response":{"output":[]}}`), typ)
	}
}

// The guarded passthrough stream, strict mode: a rule that blocks one word
// catches it wherever the model wrote it.
func TestResponsesStreamGate_ReadsEveryTextOfTheModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := codexResponsesService(t, false)
	frame := func(typ, payload string) string {
		return "event: " + typ + "\ndata: " + payload + "\n\n"
	}
	for _, tc := range []struct{ name, typ, payload string }{
		{"reasoning summary delta", "response.reasoning_summary_text.delta", `{"delta":"the plan: SECRET","item_id":"rs_1"}`},
		{"reasoning summary done", "response.reasoning_summary_text.done", `{"text":"the plan: SECRET"}`},
		{"reasoning summary part done", "response.reasoning_summary_part.done", `{"part":{"type":"summary_text","text":"SECRET"}}`},
		{"raw reasoning delta", "response.reasoning_text.delta", `{"delta":"SECRET","item_id":"rs_1"}`},
		{"refusal delta", "response.refusal.delta", `{"delta":"I will not SECRET","item_id":"msg_1"}`},
		{"refusal done", "response.refusal.done", `{"refusal":"SECRET"}`},
		{"interpreter code delta", "response.code_interpreter_call_code.delta", `{"delta":"print('SECRET')","item_id":"ci_1"}`},
		{"custom tool input delta", "response.custom_tool_call_input.delta", `{"delta":"SECRET","item_id":"ct_1"}`},
		{"MCP arguments delta", "response.mcp_call_arguments.delta", `{"delta":"{\"q\":\"SECRET\"}","item_id":"mcp_1"}`},
		{"a reasoning item done", "response.output_item.done", `{"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"SECRET"}]}}`},
		{"a refusal in a completed item", "response.output_item.done", `{"item":{"type":"message","content":[{"type":"refusal","refusal":"SECRET"}]}}`},
		{"a hosted tool's action", "response.output_item.done", `{"item":{"type":"computer_call","action":{"type":"type","text":"SECRET"}}}`},
		{"an incomplete response's output", "response.incomplete", `{"response":{"status":"incomplete","output":[{"type":"message","content":[{"type":"output_text","text":"SECRET"}]}]}}`},
		{"a failed response's output", "response.failed", `{"response":{"status":"failed","output":[{"type":"function_call","arguments":"{\"cmd\":\"SECRET\"}"}]}}`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			err := streamRawGuarded(c, strings.NewReader(frame(tc.typ, tc.payload)), nil, "synthetic", newResponsesStreamGate(svc, "", 1, 1, 1))
			require.NoError(t, err)
			body := w.Body.String()
			assert.NotContains(t, body, "SECRET", "the text is not released")
			assert.Contains(t, body, "guardrail_blocked", "and the stream is cut")
		})
	}
}

// A mask reaches the same places and leaves the event's shape intact: an
// action goes back into its payload as an object.
func TestResponsesStreamGate_MasksAnActionInPlace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := codexResponsesService(t, true)
	secret := "sk-" + strings.Repeat("a", 30)
	sse := "event: response.completed\ndata: " + `{"type":"response.completed","response":{"output":[` +
		`{"type":"local_shell_call","action":{"type":"exec","command":["curl","-H","Authorization: Bearer ` + secret + `"]}},` +
		`{"type":"message","content":[{"type":"refusal","refusal":"refusing ` + secret + `"}]}]}}` + "\n\n"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	require.NoError(t, streamRawGuarded(c, strings.NewReader(sse), nil, "synthetic", newResponsesStreamGate(svc, "", 1, 1, 1)))

	body := w.Body.String()
	require.NotContains(t, body, secret, "masked before release")
	require.NotContains(t, body, "guardrail_blocked", "a mask releases the stream")
	data := body[strings.Index(body, "data: ")+len("data: "):]
	var ev struct {
		Response struct {
			Output []map[string]any `json:"output"`
		} `json:"response"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(data)), &ev))
	require.Len(t, ev.Response.Output, 2)
	action, ok := ev.Response.Output[0]["action"].(map[string]any)
	require.True(t, ok, "the action is still an object; got %T", ev.Response.Output[0]["action"])
	command, ok := action["command"].([]any)
	require.True(t, ok, "the command is still a list; got %T", action["command"])
	assert.Len(t, command, 3)
	assert.Contains(t, body, "refusing ", "the refusal text around the mask is kept")
}

// The non-stream check reads the same texts, and a mask rewrites them where
// they sit — a refusal inside its part, an action as an object.
func TestResponsesOutputGuardrail_ReadsAndMasksTheSameTexts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "sk-" + strings.Repeat("a", 30)
	body := []byte(`{"output":[` +
		`{"type":"message","content":[{"type":"refusal","refusal":"refusing ` + secret + `"}]},` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"seen ` + secret + `"}]},` +
		`{"type":"local_shell_call","action":{"type":"exec","command":["curl ` + secret + `"]}}]}`)

	// Every text is part of what is checked.
	checked := responsesOutputTextFromRaw(body)
	for _, want := range []string{"refusing sk-", "seen sk-", `"command":["curl sk-`} {
		assert.Contains(t, checked, want)
	}

	blocking := codexResponsesService(t, false)
	h := &ResponsesHandler{guardrailSvc: blocking}
	refused := []byte(`{"output":[{"type":"message","content":[{"type":"refusal","refusal":"SECRET"}]}]}`)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	assert.NotNil(t, h.applyResponsesOutputGuardrail(c, &domain.ResponsesRequest{Model: "m"}, &refused), "a refusal is answered with a block")
	assert.Contains(t, w.Body.String(), "guardrail_blocked")

	maskSvc := codexResponsesService(t, true)
	result, err := maskSvc.Check(t.Context(), &guardrail.CheckRequest{Content: checked, Direction: guardrail.DirectionResponse, Model: "m"})
	require.NoError(t, err)
	require.NotNil(t, result, "the credentials are found in the joined text")
	require.NotEmpty(t, result.MaskedSpans)

	masked, ok := maskResponsesBody(body, result.MaskedSpans)
	require.True(t, ok)
	assert.NotContains(t, string(masked), secret, "masked wherever it was written")

	var out struct {
		Output []struct {
			Content []struct {
				Refusal string `json:"refusal"`
			} `json:"content"`
			Summary []struct {
				Text string `json:"text"`
			} `json:"summary"`
			Action map[string]any `json:"action"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal(masked, &out))
	require.Len(t, out.Output, 3)
	require.Len(t, out.Output[0].Content, 1)
	assert.Contains(t, out.Output[0].Content[0].Refusal, "refusing ")
	assert.Contains(t, out.Output[1].Summary[0].Text, "seen ")
	command, ok := out.Output[2].Action["command"].([]any)
	require.True(t, ok, "the action is an object again; got %T", out.Output[2].Action["command"])
	assert.Len(t, command, 1)
}

// When an upstream reports no usage, the turn is estimated from what the
// model wrote. The stream tally follows the guardrail's list, as the
// non-stream estimate does: reasoning, a refusal and a tool's code are output
// too, and used to be left out.
func TestResponsesStreamOutputTally_FollowsTheSameTexts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	tally := &token.Tally{}
	c.Set(responsesOutputTallyKey, tally)
	for _, typ := range []string{
		"response.output_text.delta", "response.reasoning_summary_text.delta",
		"response.refusal.delta", "response.code_interpreter_call_code.delta",
	} {
		noteResponsesDataEvent(c, []byte(`{"type":"`+typ+`","delta":"hello world","item_id":"i"}`), nil, "p", &responsesStreamPeek{})
	}
	assert.Equal(t, token.Estimate(strings.Repeat("hello world", 4)), tally.Estimate())
}

// ---- shapes the gate used to miss ----

// responsesGuardrails is a response-direction guardrail in the given stream
// mode: a keyword block ("SECRET") or a credential mask.
func responsesGuardrails(t *testing.T, mode string, mask bool) *guardrail.GuardrailService {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE system_settings (key TEXT, value TEXT)",
		"INSERT INTO system_settings VALUES ('guardrails_enabled','true'),('guardrails_stream_mode','" + mode + "')",
		"CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	typ, action, cfg := "keyword_filter", "block", `{"blocklist":["SECRET"]}`
	if mask {
		typ, action, cfg = "credential_detection", "mask", `{}`
	}
	if err := db.Exec("INSERT INTO guardrail_rules (id,name,type,direction,enabled,config,severity,action) VALUES (1,'synthetic',?,'response',true,?,'high',?)", typ, cfg, action).Error; err != nil {
		t.Fatal(err)
	}
	svc := guardrail.NewGuardrailService(db, nil)
	svc.RefreshSettings(t.Context())
	return svc
}

func responsesRelayBody(t *testing.T, svc *guardrail.GuardrailService, sse string) string {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if err := streamRawGuarded(c, strings.NewReader(sse), nil, "synthetic", newResponsesStreamGate(svc, "", 1, 1, 1)); err != nil {
		t.Logf("relay error: %v", err)
	}
	return w.Body.String()
}

// A stream of bare data: lines is legal SSE — the event's name is in the
// payload's "type". The gate used to take the event's name from the event:
// line alone, so such a stream was checked as no event at all and went out
// under an empty name.
func TestResponsesStreamGate_DataOnlyLinesAreChecked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "data: " + `{"type":"response.output_text.delta","item_id":"i1","delta":"the SECRET"}` + "\n\n"
	for _, mode := range []string{"window", "strict"} {
		body := responsesRelayBody(t, responsesGuardrails(t, mode, false), secret)
		assert.Contains(t, body, "guardrail_blocked", "%s: a blocked word in a bare data: line goes out unchallenged: %q", mode, body)
		if mode == "strict" {
			// Window mode forwards as it reads: the word is out, and the
			// stream ends on it. Strict mode holds the event back.
			assert.NotContains(t, body, "SECRET", body)
		}
	}
	// A clean bare stream keeps its framing: no event: line is invented.
	const clean = "data: " + `{"type":"response.output_text.delta","item_id":"i1","delta":"fine"}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"id":"r","output":[{"type":"message","content":[{"type":"output_text","text":"fine"}]}]}}` + "\n\n" +
		"data: [DONE]\n\n"
	body := responsesRelayBody(t, responsesGuardrails(t, "window", false), clean)
	for _, line := range []string{
		"data: " + `{"type":"response.output_text.delta","item_id":"i1","delta":"fine"}` + "\n",
		"data: " + `{"type":"response.completed","response":{"id":"r","output":[{"type":"message","content":[{"type":"output_text","text":"fine"}]}]}}` + "\n",
	} {
		assert.Contains(t, body, line, "window mode forwards the upstream's lines as it framed them")
	}
	assert.NotContains(t, body, "event:", "window mode forwards the upstream's lines as it framed them; body=%q", body)
	assert.Contains(t, body, "data: [DONE]\n\n", "the terminator stays a bare data: line; body=%q", body)
	body = responsesRelayBody(t, responsesGuardrails(t, "strict", false), clean)
	assert.Contains(t, body, "fine")
	assert.NotContains(t, body, "event: \n", "strict mode names the events it releases; body=%q", body)
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"), "the terminator stays a bare data: line; body=%q", body)
}

// In strict mode with a mask rule every event that repeats the text is
// masked. The refusal of a part is repeated in content_part.done under
// "refusal", which used to be released as it was.
func TestResponsesStreamGate_RefusalPartIsMasked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "sk-" + strings.Repeat("a", 30)
	ev := func(typ, payload string) string { return "event: " + typ + "\ndata: " + payload + "\n\n" }
	sse := ev("response.refusal.delta", `{"type":"response.refusal.delta","item_id":"m1","delta":"`+secret+`"}`) +
		ev("response.refusal.done", `{"type":"response.refusal.done","refusal":"`+secret+`"}`) +
		ev("response.content_part.done", `{"type":"response.content_part.done","item_id":"m1","part":{"type":"refusal","refusal":"`+secret+`"}}`) +
		ev("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m1","content":[{"type":"refusal","refusal":"`+secret+`"}]}}`)
	body := responsesRelayBody(t, responsesGuardrails(t, "strict", true), sse)
	assert.NotContains(t, body, secret)
	assert.Contains(t, body, "event: response.content_part.done", "the event is released, masked; body=%q", body)
}

// responsesSecretStream is a translated upstream that streams a credential.
type responsesSecretStreamProvider struct{}

func (responsesSecretStreamProvider) Name() string { return "zz-secret" }

func (responsesSecretStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (responsesSecretStreamProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Content: "my key is sk-" + strings.Repeat("b", 30)}}}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{}, FinishReason: func() *string { s := "stop"; return &s }()}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// The translated stream (3B) in strict mode with a mask rule: the deltas were
// masked, and then the terminal events — output_text.done, content_part.done,
// output_item.done, response.completed — repeated the unmasked text, because
// they were written around the gate.
func TestResponsesTranslatedStream_StrictMaskReachesTheTerminalEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "sk-" + strings.Repeat("b", 30)
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "zz-secret", prov: responsesSecretStreamProvider{}, weight: 1})
	f.h.guardrailSvc = responsesGuardrails(t, "strict", true)

	w := f.postBody(t, `{"model":"test-model","input":"hi","stream":true}`)
	f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), secret, "the client's whole stream, terminal events included")
	assert.Contains(t, w.Body.String(), "event: response.completed", "the stream still ends; body=%s", w.Body.String())
}

// The strict buffer cap is on what the model wrote. The done and terminal
// events repeat the deltas' text and used to count again, so a fifth of the
// configured cap was the real limit.
func TestResponsesStreamGate_CapCountsWhatWasWritten(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := responsesGuardrails(t, "strict", false)
	build := func(chars int) string {
		text := strings.Repeat(strings.Repeat("x", 999)+" ", chars/1000)
		ev := func(typ, payload string) string { return "event: " + typ + "\ndata: " + payload + "\n\n" }
		return ev("response.output_text.delta", `{"type":"response.output_text.delta","item_id":"m1","delta":"`+text+`"}`) +
			ev("response.output_text.done", `{"type":"response.output_text.done","item_id":"m1","text":"`+text+`"}`) +
			ev("response.content_part.done", `{"type":"response.content_part.done","item_id":"m1","part":{"type":"output_text","text":"`+text+`"}}`) +
			ev("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m1","content":[{"type":"output_text","text":"`+text+`"}]}}`) +
			ev("response.completed", `{"type":"response.completed","response":{"id":"r","output":[{"type":"message","id":"m1","content":[{"type":"output_text","text":"`+text+`"}]}]}}`)
	}
	// Five copies of 21000 characters are 105000 runes: over the cap when the copies count.
	body := responsesRelayBody(t, svc, build(21000))
	assert.Contains(t, body, "event: response.completed", "a 21000-character answer is released; body=%s", body[:min(len(body), 200)])
	assert.NotContains(t, body, "guardrail_blocked")
	// Past the cap itself, the stream fails closed.
	body = responsesRelayBody(t, svc, build(150000))
	assert.Contains(t, body, "guardrail_blocked", "a 150000-character answer is over the cap")
}
