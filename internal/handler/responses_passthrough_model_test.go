package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The passthrough used to forward the client's "model" as it was: a mapping
// named unlike the model its upstream serves — "test-model" behind
// "raw-model", as in every fixture of this package — asked that upstream for a
// model it does not have. The body the upstream receives now names the route's
// model, and is otherwise the client's bytes.

// passthroughClientBody carries what must be left alone by a rewrite of the
// model alone: the key order, the spaces, a number the client wrote with a
// fraction, a field the gateway does not model, and a "model" nested in it.
const passthroughClientBody = `{"model":"test-model", "input":"say \"model\"", "x_vendor":{"a":1.50,"model":"inner"}, "instructions":"hi"}`

func passthroughAnswered() []responsesAnswer {
	return []responsesAnswer{{status: http.StatusOK, body: `{"id":"resp_1","object":"response","status":"completed","model":"raw-model","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}`}}
}

const passthroughStream = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","output":[]}}` + "\n\n" +
	"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"msg_1","delta":"ok"}` + "\n\n" +
	ttftCompleted + "\n\n"

func TestResponses3A_NonStreamAsksTheUpstreamForTheRoutesModel(t *testing.T) {
	t.Parallel()
	up := &responsesScriptedProvider{name: "raw", answers: passthroughAnswered()}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.postBody(t, passthroughClientBody)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"output_text"`, "the upstream's answer is relayed")
	require.Equal(t, []string{strings.Replace(passthroughClientBody, `"test-model"`, `"raw-model"`, 1)}, up.received(),
		"the model is the route's; every other byte is the client's")
	rows := f.row(t, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, "test-model", rows[0].ModelRequested, "the row names the model the client asked for")
	assert.Equal(t, "raw-model", rows[0].ModelUsed, "and the one that served it")
}

func TestResponses3A_StreamAsksTheUpstreamForTheRoutesModel(t *testing.T) {
	t.Parallel()
	up := &responsesScriptedProvider{name: "raw"}
	up.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return io.NopCloser(strings.NewReader(passthroughStream)), http.StatusOK, nil, nil
	}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.postBody(t, `{"model":"test-model","input":"hi","stream":true}`)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "response.completed", "the stream is relayed to its end")
	require.Equal(t, []string{`{"model":"raw-model","input":"hi","stream":true}`}, up.received())
}

// The chain's routes may sit on different upstreams, each with its own name
// for the model: every route is asked in its own name.
func TestResponses3A_EachRouteIsAskedForItsOwnModel(t *testing.T) {
	t.Parallel()
	down := &responsesScriptedProvider{name: "raw-down", answers: []responsesAnswer{{status: 503, body: responsesVendorError}}}
	up := &responsesScriptedProvider{name: "raw2", answers: passthroughAnswered()}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: down.name, prov: down, weight: 1, extra: `{"supports_responses":true}`},
		responsesRouteSpec{name: up.name, prov: up, weight: 0, extra: `{"supports_responses":true}`},
	)

	w := f.postBody(t, `{"model":"test-model","input":"hi"}`)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, []string{`{"model":"raw-down-model","input":"hi"}`}, down.received())
	require.Equal(t, []string{`{"model":"raw2-model","input":"hi"}`}, up.received())
	rows := f.row(t, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, "raw2-model", rows[0].ModelUsed)
}

// A mapping named like the model its upstream serves has nothing to replace:
// the body goes upstream exactly as the client wrote it, down to a model value
// spelled through JSON escapes.
func TestResponses3A_SameModelNameForwardsTheClientsBytes(t *testing.T) {
	t.Parallel()
	const body = `{"model":"test-mod\u0065l", "input":"hi", "x_vendor":{"a":1.50}}`
	up := &responsesScriptedProvider{name: "raw", answers: passthroughAnswered()}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`, model: "test-model"})

	w := f.postBody(t, body)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, []string{body}, up.received(), "the client's bytes, untouched")
}

// The gateway reads a key through its JSON escapes, and so does the rewrite:
// the field is found and its value replaced, the key left as the client
// spelled it.
func TestResponses3A_ModelKeySpelledThroughEscapes(t *testing.T) {
	t.Parallel()
	up := &responsesScriptedProvider{name: "raw", answers: passthroughAnswered()}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.postBody(t, `{"\u006dodel":"test-model","input":"hi"}`)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, []string{`{"\u006dodel":"raw-model","input":"hi"}`}, up.received())
}
