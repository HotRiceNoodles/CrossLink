package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The passthrough's answer named the model the upstream served the request
// under — the mapping's upstream model — while the translated lane and the
// chat and messages lanes answer in the model the client asked for. A mapping
// named unlike its model ("test-model" behind "raw-model", as in every
// fixture of this package) showed the client a name it never used. The
// passthrough's answer now names the client's model too, and is otherwise the
// upstream's bytes.

// passthroughAnswerBody carries what must be left alone by a rename of the
// model alone: the spaces, a model nested in the answer that is not the
// answer's, and the usage.
const passthroughAnswerBody = `{"id": "resp_1", "object": "response", "status": "completed", "model": "raw-model", "output": [{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}], "metadata": {"model": "the client's own key"}, "usage": {"input_tokens": 3, "output_tokens": 1}}`

func passthroughAnsweredWith(body string) []responsesAnswer {
	return []responsesAnswer{{status: http.StatusOK, body: body}}
}

func TestResponses3A_NonStreamAnswerNamesTheClientsModel(t *testing.T) {
	t.Parallel()
	up := &responsesScriptedProvider{name: "raw", answers: passthroughAnsweredWith(passthroughAnswerBody)}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.postBody(t, passthroughClientBody)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, strings.Replace(passthroughAnswerBody, `"model": "raw-model"`, `"model": "test-model"`, 1), w.Body.String(),
		"the answer names the model the client asked for; every other byte is the upstream's")
	rows := f.row(t, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, "test-model", rows[0].ModelRequested)
	assert.Equal(t, "raw-model", rows[0].ModelUsed, "the row still says which model served it")
	assert.Equal(t, 3, rows[0].InputTokens, "the upstream's usage is still read off the answer")
}

// The answer is told in the client's model whichever other name the upstream
// answered in: a mapping named like its model, served by the model's dated
// variant.
func TestResponses3A_NonStreamAnswerOfAnotherVariantOfTheModel(t *testing.T) {
	t.Parallel()
	up := &responsesScriptedProvider{name: "raw", answers: passthroughAnsweredWith(`{"id":"resp_1","status":"completed","model":"raw-model-2026-03-01"}`)}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`, model: "test-model"})

	w := f.postBody(t, `{"model":"test-model","input":"hi"}`)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, `{"id":"resp_1","status":"completed","model":"test-model"}`, w.Body.String(), "the client is answered in the name it asked for")
}

// An answer that already names the client's model — or names none — is
// relayed as it came.
func TestResponses3A_NonStreamAnswerLeftAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, answer string }{
		{"already in the client's model", `{"id":"resp_1","model":"test-model","x":1.50}`},
		{"without a model", `{"id":"resp_1","status":"completed"}`},
		{"with a model that is not a string", `{"id":"resp_1","model":null}`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up := &responsesScriptedProvider{name: "raw", answers: passthroughAnsweredWith(tc.answer)}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

			w := f.postBody(t, `{"model":"test-model","input":"hi"}`)

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, tc.answer, w.Body.String(), "the upstream's bytes, as they came")
		})
	}
}

// An idempotent replay hands back what the client was given — the answer in
// the client's model — not the upstream's.
func TestResponses3A_ReplayedAnswerNamesTheClientsModel(t *testing.T) {
	t.Parallel()
	up := &responsesScriptedProvider{name: "raw", answers: passthroughAnsweredWith(passthroughAnswerBody)}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	first := f.post(t, "k1")
	second := f.post(t, "k1")

	require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())
	require.Equal(t, http.StatusOK, second.Code, "body=%s", second.Body.String())
	assert.Contains(t, first.Body.String(), `"model": "test-model"`, "the answer, in the client's model")
	assert.Contains(t, second.Body.String(), `"model":"test-model"`, "the replay hands back that answer — the cache keeps it compacted")
	for _, w := range []*httptest.ResponseRecorder{first, second} {
		assert.NotContains(t, w.Body.String(), "raw-model")
	}
	require.Len(t, up.received(), 1, "the replay reached no upstream")
}

// passthroughStreamUpstream is a passthrough stream as an upstream frames it:
// the response object on created, in_progress and completed — each naming the
// upstream's model — a named delta and a bare data: delta that carry none.
const passthroughStreamUpstream = "event: response.created\n" +
	`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"raw-model","output":[]}}` + "\n\n" +
	"event: response.in_progress\n" +
	`data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"raw-model","output":[]}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","delta":"o"}` + "\n\n" +
	`data: {"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_1","delta":"k"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"raw-model","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n"

func TestResponses3A_StreamAnswerNamesTheClientsModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sse string }{
		{"as an upstream frames it", passthroughStreamUpstream},
		{"CRLF line endings and no space after the colon", strings.ReplaceAll(strings.ReplaceAll(passthroughStreamUpstream, "data: {", "data:{"), "\n", "\r\n")},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up := &responsesScriptedProvider{name: "raw"}
			up.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
				return io.NopCloser(strings.NewReader(tc.sse)), http.StatusOK, nil, nil
			}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

			w := f.postBody(t, `{"model":"test-model","input":"hi","stream":true}`)

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, strings.ReplaceAll(tc.sse, `"model":"raw-model"`, `"model":"test-model"`), w.Body.String(),
				"every event names the model the client asked for; the framing and the deltas are the upstream's")
			rows := f.row(t, 1)
			require.Len(t, rows, 1)
			assert.Equal(t, "raw-model", rows[0].ModelUsed, "the row still says which model served it")
			assert.Equal(t, 3, rows[0].InputTokens, "the terminal event's usage is still read")
			assert.Equal(t, 1, rows[0].OutputTokens)
		})
	}
}

func TestResponses3A_StreamAnswerAlreadyInTheClientsModel(t *testing.T) {
	t.Parallel()
	sse := strings.ReplaceAll(passthroughStreamUpstream, `"model":"raw-model"`, `"model":"test-model"`)
	up := &responsesScriptedProvider{name: "raw"}
	up.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return io.NopCloser(strings.NewReader(sse)), http.StatusOK, nil, nil
	}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`, model: "test-model"})

	w := f.postBody(t, `{"model":"test-model","input":"hi","stream":true}`)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, sse, w.Body.String(), "the upstream's bytes, as they came")
}

// Under the guardrail too, in either stream mode: the events the client
// receives — passed through in window mode, released after the verdict in
// strict mode — name the client's model.
func TestResponses3A_GuardedStreamAnswerNamesTheClientsModel(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"window", "strict"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, w := newRelayContext(t)
			c.Set(responsesClientModelKey, "test-model")
			gate := newResponsesStreamGate(responsesGuardrails(t, mode, false), "", 1, 1, 1)
			require.NoError(t, streamRawGuarded(c, strings.NewReader(passthroughStreamUpstream), nil, "synthetic", gate))

			out := w.Body.String()
			assert.Equal(t, 3, strings.Count(out, `"model":"test-model"`), "created, in_progress and completed; body=%s", out)
			assert.NotContains(t, out, "raw-model")
			assert.Contains(t, out, `"delta":"k"`, "the deltas are relayed")
		})
	}
}

// The two relays read the model off the same events: an event that carries no
// response object, or none the relay can name, is handed on as it is.
func TestResponsesEventForClient(t *testing.T) {
	t.Parallel()
	c, _ := newRelayContext(t)
	c.Set(responsesClientModelKey, "alias")
	for _, tc := range []struct {
		name    string
		payload string
		model   string
		want    string
	}{
		{"a response naming another model", `{"type":"response.created","response":{"id":"r","model":"upstream"}}`, "upstream", `{"type":"response.created","response":{"id":"r","model":"alias"}}`},
		{"a delta", `{"type":"response.output_text.delta","delta":"a"}`, "", `{"type":"response.output_text.delta","delta":"a"}`},
		{"a response already in the client's model", `{"type":"response.created","response":{"model":"alias"}}`, "alias", `{"type":"response.created","response":{"model":"alias"}}`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, string(responsesEventForClient(c, []byte(tc.payload), tc.model)))
		})
	}
	t.Run("a request that named no model: nothing is renamed", func(t *testing.T) {
		t.Parallel()
		c, _ := newRelayContext(t)
		const payload = `{"type":"response.created","response":{"id":"r","model":"upstream"}}`
		assert.Equal(t, payload, string(responsesEventForClient(c, []byte(payload), "upstream")))
	})
}

// A data: line keeps its framing when its payload is replaced.
func TestResponsesLineWithPayload(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "data: {\"model\":\"b\"}\n", string(responsesLineWithPayload([]byte("data: {\"model\":\"a\"}\n"), []byte(`{"model":"a"}`), []byte(`{"model":"b"}`))))
	assert.Equal(t, "data:{\"model\":\"b\"}\r\n", string(responsesLineWithPayload([]byte("data:{\"model\":\"a\"}\r\n"), []byte(`{"model":"a"}`), []byte(`{"model":"b"}`))))
	assert.Equal(t, "data: x", string(responsesLineWithPayload([]byte("data: x"), []byte(`{"model":"a"}`), []byte(`{"model":"b"}`))), "a payload that is not in the line leaves it as it is")
}
