package handler

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upstream that answers 200 with an error object did not serve the request
// on the passthrough lane either. Its body was relayed as a 200 success and
// booked as one: nothing to retry for the client, the route healthy.

const responsesErrorIn200 = `{"type":"error","code":"server_error","message":"the model is overloaded"}`

// With a route behind it, the chain moves on.
func TestResponses3A_ErrorInsideA200_MovesOnToTheNextRoute(t *testing.T) {
	lying := &responsesScriptedProvider{name: "raw-lying", answers: []responsesAnswer{{status: 200, body: responsesErrorIn200}}}
	backup := &responsesScriptedProvider{name: "raw-backup"}
	backup.answers = []responsesAnswer{{status: 200, body: `{"id":"resp_2","status":"completed","output":[{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"served by the backup"}]}],"usage":{"input_tokens":3,"output_tokens":2}}`}}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: lying.name, prov: lying, weight: 1000, extra: passthrough},
		responsesRouteSpec{name: backup.name, prov: backup, weight: 1, extra: passthrough},
	)

	w := f.postBody(t, `{"model":"test-model","input":"hello"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "served by the backup", "the lying route's body is never handed to the client")
	assert.NotContains(t, w.Body.String(), `"type":"error"`)
}

// Alone, the client gets the upstream's error under a failing status — not an
// empty 200 — and the row says what really happened.
func TestResponses3A_ErrorInsideA200_AloneIsTheUpstreamsError(t *testing.T) {
	f := newResponsesRawFixture(t, passthrough, responsesAnswer{status: 200, body: responsesErrorIn200})

	w := f.post(t, 7, `{"model":"test-model","input":"hi"}`)
	rows := waitForUsageRows(t, f.db, 1)
	require.Equal(t, http.StatusBadGateway, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "the model is overloaded")

	row := rows[0]
	assert.Equal(t, http.StatusBadGateway, row.StatusCode)
	require.NotNil(t, row.UpstreamStatus)
	assert.Equal(t, 200, *row.UpstreamStatus, "the status the upstream really sent")
	assert.Equal(t, "test-model", row.ModelRequested)
	assert.Contains(t, string(row.Attempts), `"success":false`, "attempts=%s", string(row.Attempts))
	assert.Zero(t, row.OutputTokens, "nothing was generated")
}

// A Responses object whose status is "failed" is a response — the API's own way
// of reporting a failure — and is relayed as it came.
func TestResponses3A_FailedResponseObjectIsRelayedAsItCame(t *testing.T) {
	f := newResponsesRawFixture(t, passthrough, responsesAnswer{status: 200,
		body: `{"id":"resp_f","object":"response","status":"failed","output":[],"error":{"code":"server_error","message":"the model failed"}}`})

	w := f.post(t, 7, `{"model":"test-model","input":"hi"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"status":"failed"`)
	assert.Equal(t, int64(1), f.provider.calls.Load())
}
