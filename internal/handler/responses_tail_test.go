package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tail of a finished passthrough stream is bounded, as the provider's
// stream readers bound theirs (see stream_tail_test.go there): once the
// terminal event went by, an upstream that sends no [DONE] and holds the
// connection costs the client the tail window — not the idle timeout — and is
// not reported as an interruption.

const responsesSSECompletedWithUsage = "event: response.completed\ndata: " +
	`{"type":"response.completed","response":{"id":"resp_s","status":"completed","usage":{"input_tokens":11,"output_tokens":7}}}` + "\n\n"

// shortResponsesTail makes the tail window short for one test and restores it
// after. The window is package state in provider: tests that set it do not
// run in parallel.
func shortResponsesTail(t *testing.T, d time.Duration) {
	t.Helper()
	prev := provider.StreamTailTimeout()
	provider.SetStreamTailTimeout(d)
	t.Cleanup(func() { provider.SetStreamTailTimeout(prev) })
}

// TestResponsesStream_TerminalThenHold_TailEndsTheStream is the whole path: an
// upstream that sent response.completed and then held the connection open
// used to hold the relay until the idle watchdog cut the stream — the client
// waited it out and was told a complete answer was interrupted.
func TestResponsesStream_TerminalThenHold_TailEndsTheStream(t *testing.T) {
	shortResponsesTail(t, 150*time.Millisecond)

	stream := responsesSSECreated + responsesSSEDelta("whole answer") + responsesSSECompletedWithUsage
	up := &responsesScriptedProvider{name: "raw-holds", respond: func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return &responsesStalledBody{prefix: []byte(stream), closed: make(chan struct{})}, 200, nil, nil
	}}
	f := newResponsesStreamFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	started := time.Now()
	body := awaitStream(t, f.postInBackground(t))
	assert.Less(t, time.Since(started), 3*time.Second, "the relay must not sit on a finished stream")
	assert.Contains(t, body, responsesSSEDelta("whole answer"))
	assert.Contains(t, body, "response.completed")
	assert.NotContains(t, body, "stream_interrupted", "a complete answer is not an interruption")

	rows := waitForUsageRows(t, f.db, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, 11, rows[0].InputTokens, "settled on the terminal event's usage")
	assert.Equal(t, 7, rows[0].OutputTokens)
	assert.True(t, f.health.IsHealthyModel(up.name, up.name+"-model"), "a stream that reached its terminal event is the route's success")
}

// A line the upstream was still writing when the window passed is not a line
// it wrote: it is not sent on as a whole one.
func TestResponsesRelay_TailDoesNotSendTheHalfWrittenLine(t *testing.T) {
	shortResponsesTail(t, 150*time.Millisecond)

	stream := responsesSSECreated + responsesSSECompletedWithUsage + "data: {\"type\":\"MARKER-half-written"
	body := &responsesStalledBody{prefix: []byte(stream), closed: make(chan struct{})}
	tail := provider.NewStreamTail(body)
	defer tail.Stop()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(responsesTailKey, tail)

	started := time.Now()
	err := streamRawWithPeek(c, body, nil, "raw")
	require.NoError(t, err, "a stream that passed its terminal event is complete")
	assert.Less(t, time.Since(started), 3*time.Second)
	out := w.Body.String()
	assert.Contains(t, out, "response.completed")
	assert.NotContains(t, out, "MARKER-half-written")
}

// The guarded relay — strict (everything is held until the verdict) and
// window (events go out as they are checked) — closes out the same way.
func TestResponsesRelay_GuardedTerminalThenHold_TailEndsTheStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := codexResponsesService(t, false)
	for _, mode := range []string{"strict", "window"} {
		t.Run(mode, func(t *testing.T) {
			shortResponsesTail(t, 150*time.Millisecond)
			body := &responsesStalledBody{prefix: []byte(responsesSSECreated + responsesSSEDelta("whole answer") + responsesSSECompletedWithUsage), closed: make(chan struct{})}
			tail := provider.NewStreamTail(body)
			defer tail.Stop()
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Set(responsesTailKey, tail)
			gate := newResponsesStreamGate(svc, "", 1, 1, 1)
			if mode == "window" {
				gate.strict = false
				gate.groups = nil
			}

			started := time.Now()
			err := streamRawGuarded(c, body, nil, "synthetic", gate)
			require.NoError(t, err)
			assert.Less(t, time.Since(started), 3*time.Second)
			out := w.Body.String()
			assert.Contains(t, out, "response.completed")
			assert.Contains(t, out, "whole answer")
			assert.NotContains(t, out, "stream_interrupted")
			assert.True(t, c.GetBool(responsesRawTerminalKey))
		})
	}
}

// A stream that reached no terminal event is not finished, and the tail does
// not end it: only the idle watchdog or the client does, as before.
func TestResponsesRelay_NoTerminalThenHold_TailNotArmed(t *testing.T) {
	shortResponsesTail(t, 100*time.Millisecond)

	body := &responsesStalledBody{prefix: []byte(responsesSSECreated + responsesSSEDelta("first")), closed: make(chan struct{})}
	tail := provider.NewStreamTail(body)
	defer tail.Stop()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(responsesTailKey, tail)

	done := make(chan error, 1)
	go func() { done <- streamRawWithPeek(c, body, nil, "raw") }()
	select {
	case err := <-done:
		t.Fatalf("the relay ended on its own (%v): the tail cut a stream that was not finished", err)
	case <-time.After(500 * time.Millisecond):
	}
	assert.False(t, tail.Lapsed(), "the window never started: no terminal event went by")

	_ = body.Close() // the test ends the stream, as a transport failure would
	require.Error(t, <-done, "a stream cut before its terminal event is the relay's failure")
	assert.Contains(t, w.Body.String(), responsesSSEDelta("first"))
	assert.False(t, c.GetBool(responsesRawTerminalKey))
}
