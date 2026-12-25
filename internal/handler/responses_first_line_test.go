package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Connected is not served on the passthrough lane either: the stream is the
// route's only once it showed its first line.

const responsesStreamAnswer = "event: response.created\ndata: " +
	`{"type":"response.created","response":{"id":"resp_2","object":"response","status":"in_progress","output":[]}}` + "\n\n" +
	"event: response.completed\ndata: " +
	`{"type":"response.completed","response":{"id":"resp_2","object":"response","status":"completed","output":[{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"served by the backup"}]}],"usage":{"input_tokens":3,"output_tokens":2}}}` + "\n\n"

// A 200 that opened the stream and closed it without a line is the route's
// failure: the next route is asked.
func TestResponses3A_AStreamThatShowsNothingFailsOverToTheNextRoute(t *testing.T) {
	empty := &responsesScriptedProvider{name: "raw-empty", answers: []responsesAnswer{{status: 200, body: ""}}}
	backup := &responsesScriptedProvider{name: "raw-backup", answers: []responsesAnswer{{status: 200, body: responsesStreamAnswer}}}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: empty.name, prov: empty, weight: 1000, extra: passthrough},
		responsesRouteSpec{name: backup.name, prov: backup, weight: 1, extra: passthrough},
	)

	w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "served by the backup", "the empty route is never the client's answer")
	assert.Equal(t, int64(1), backup.calls.Load())
	if empty.calls.Load() == 0 {
		t.Log("the backup won the weighted primary pick; the empty route was skipped")
	}
}

// Alone, it is a failed dispatch with a status code — not a 200 that ends in
// stream_interrupted.
func TestResponses3A_AStreamThatShowsNothingAloneIsTheUpstreamsFailure(t *testing.T) {
	empty := &responsesScriptedProvider{name: "raw-empty", answers: []responsesAnswer{{status: 200, body: ""}}}
	g := newResponsesRefusalFixture(t, responsesRouteSpec{name: empty.name, prov: empty, weight: 1, extra: passthrough})

	w := g.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
	g.row(t, 1)
	require.Equal(t, http.StatusBadGateway, w.Code, "body=%s", w.Body.String())
	assert.NotContains(t, w.Body.String(), "stream_interrupted")
}

// delayedFirstRead holds its first Read back, like an upstream that opened the
// stream and is still thinking.
type delayedFirstRead struct {
	r     io.Reader
	wait  bool
	delay time.Duration
}

func (d *delayedFirstRead) Read(p []byte) (int, error) {
	if d.wait {
		d.wait = false
		time.Sleep(d.delay)
	}
	return d.r.Read(p)
}

func TestResponses3A_KeepsTheClientConnectionWarmWhileWaitingForTheFirstLine(t *testing.T) {
	service.SetStreamKeepAliveInterval(10 * time.Millisecond)
	defer service.SetStreamKeepAliveInterval(0)

	f := newResponsesRawFixture(t, passthrough)
	f.provider.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return io.NopCloser(&delayedFirstRead{r: strings.NewReader(responsesStreamAnswer), wait: true, delay: 60 * time.Millisecond}), http.StatusOK, nil, nil
	}
	w := f.post(t, 7, `{"model":"test-model","input":"hi","stream":true}`)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	require.True(t, strings.HasPrefix(body, keepAliveLine), "the first bytes on the wire are keep-alives; body=%q", body)
	assert.Contains(t, body, "event: response.created")
	assert.Contains(t, body, "event: response.completed")
	assert.NotContains(t, body, "stream_interrupted")
}
