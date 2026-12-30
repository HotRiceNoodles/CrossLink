package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A playground Responses stream ends with a usage event of the playground's
// own — the chat stream's {"type":"usage"}, on a data: line. The console reads
// a relayed stream unread and a translated one event by event; neither told it
// what only the gateway measures: the turn's time to first token and its
// latency. A relayed stream does not even show its tokens outside the raw JSON.
// The event is sent as the chat stream sends it: for a turn that ran to its
// end, and for one whose stream broke off — after the event that says so — but
// not when the guardrail ended the stream or nobody is listening.

// pgResponsesClientUsage is what that event carries.
type pgResponsesClientUsage struct {
	Input        int    `json:"input"`
	Output       int    `json:"output"`
	LatencyMs    int64  `json:"latency_ms"`
	FirstTokenMs *int   `json:"first_token_ms"`
	Provider     string `json:"provider"`
}

// playgroundResponsesUsageEvent decodes the usage event out of a stream body.
// The event must stand on its own — the blank line before it sees to that even
// when the upstream's last line was not closed by one — or a console reading
// the stream merges it into the event ahead of it.
func playgroundResponsesUsageEvent(t *testing.T, body string) (pgResponsesClientUsage, int) {
	t.Helper()
	at := strings.Index(body, `"type":"usage"`)
	require.NotEqual(t, -1, at, "no usage event in the stream body:\n%s", body)
	line, _, _ := strings.Cut(body[at:], "\n")
	// The line begins with the data: prefix; the event's keys are sorted.
	prefix := body[:at]
	start := strings.LastIndex(prefix, "data: ") + len("data: ")
	var ev struct {
		Data pgResponsesClientUsage `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body[start:at+len(line)]), &ev), "usage line: %s", body[start:at+len(line)])
	require.True(t, strings.HasSuffix(body[:start-len("data: ")], "\n\n"), "the usage event is its own SSE event:\n…%q", body[max(0, start-80):at+len(line)])
	return ev.Data, at
}

func TestPlaygroundResponses_PassthroughStream_EndsWithAUsageEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rest string
	}{
		{"the upstream closed its last event", pgTTFTFirstWriting + pgTTFTCompleted},
		// The relay copies the line through unfinished; the usage event must
		// still be an event of its own after it.
		{"the upstream's last line was cut before its blank line", pgTTFTFirstWriting + strings.TrimRight(pgTTFTCompleted, "\n")},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up := &pgSlowStartResponses{
				pgResponsesUpstream: pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}},
				head:                pgTTFTOpening,
				rest:                tc.rest,
			}
			h, db := newResponsesPlaygroundWith(t, up, pgRespExtra)
			c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)
			h.Responses(c)

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			body := w.Body.String()
			assert.Contains(t, body, "event: response.completed", "the upstream's stream is relayed as is")

			ev, at := playgroundResponsesUsageEvent(t, body)
			assert.Equal(t, 1000, ev.Input, "the tokens are the upstream's, read off the terminal event")
			assert.Equal(t, 50, ev.Output)
			assert.Equal(t, "fake", ev.Provider)
			require.NotNil(t, ev.FirstTokenMs, "the usage event carries the time to first token")
			row := waitForPlaygroundRow(t, db)
			require.NotNil(t, row.FirstTokenMs)
			assert.Equal(t, *row.FirstTokenMs, *ev.FirstTokenMs, "the console is told what the row records")
			assert.GreaterOrEqual(t, ev.LatencyMs, int64(*ev.FirstTokenMs))
			assert.Greater(t, at, strings.Index(body, "event: response.completed"), "it follows the upstream's last event")
		})
	}
}

func TestPlaygroundResponses_TranslatedStream_EndsWithAUsageEvent(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlaygroundWith(t, &pgSlowStartChat{pgStreamProvider: pgStreamProvider{name: "fake"}, first: domain.OpenAIChunkDelta{Content: "hello"}}, "")
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)
	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	assert.Contains(t, body, "event: response.completed", "the stream ran to its terminal event")

	ev, at := playgroundResponsesUsageEvent(t, body)
	assert.Equal(t, 10, ev.Input)
	assert.Equal(t, 5, ev.Output)
	require.NotNil(t, ev.FirstTokenMs, "the usage event carries the time to first token")
	row := waitForPlaygroundRow(t, db)
	require.NotNil(t, row.FirstTokenMs)
	assert.Equal(t, *row.FirstTokenMs, *ev.FirstTokenMs, "the console is told what the row records")
	assert.Equal(t, 1, strings.Count(body, "data: [DONE]"), "the stream ends with a single [DONE]")
	assert.Less(t, at, strings.LastIndex(body, "data: [DONE]"), "it goes before the stream's [DONE]")
}

// A stream the upstream cut before its terminal event still tells the console
// what the turn took — as the chat stream does for a stream that broke off —
// after the event that says so. It reports no usage, so the turn is the
// gateway's estimate, and still times the first token that did arrive.
func TestPlaygroundResponses_PassthroughStreamCutShort_StillEndsWithAUsageEvent(t *testing.T) {
	t.Parallel()
	up := &pgSlowStartResponses{
		pgResponsesUpstream: pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}},
		head:                pgTTFTOpening,
		rest:                pgTTFTFirstWriting, // the upstream ends without a terminal event
	}
	h, db := newResponsesPlaygroundWith(t, up, pgRespExtra)
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)
	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	require.Contains(t, body, "upstream stream ended before completion")
	row := waitForPlaygroundRow(t, db)
	assert.True(t, row.TokensEstimated, "a stream cut before its terminal event is estimated")
	assert.Equal(t, 1, row.OutputTokens, "the text the upstream did produce: token.Estimate(\"Hello\")")
	assert.Equal(t, model.StreamEndInterrupted, row.StreamEnd)
	require.NotNil(t, row.FirstTokenMs, "the first token that did arrive is timed")
	ev, at := playgroundResponsesUsageEvent(t, body)
	assert.Equal(t, *row.FirstTokenMs, *ev.FirstTokenMs, "the console is told what the row records")
	assert.Equal(t, row.InputTokens, ev.Input, "as for the tokens")
	assert.Equal(t, row.OutputTokens, ev.Output)
	assert.Equal(t, "fake", ev.Provider)
	assert.Greater(t, at, strings.Index(body, `"type":"stream_error"`), "it follows the event that ends the stream for the client")
}

func TestPlaygroundResponses_TranslatedStreamCutShort_StillEndsWithAUsageEvent(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlaygroundWith(t, &pgCutStreamProvider{name: "fake"}, "")
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)
	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	require.Contains(t, body, "upstream stream interrupted")
	assert.NotContains(t, body, "[DONE]", "a cut-off stream is still not dressed up as a complete answer")
	row := waitForPlaygroundRow(t, db)
	ev, at := playgroundResponsesUsageEvent(t, body)
	assert.Equal(t, "fake", ev.Provider)
	assert.Equal(t, row.FirstTokenMs, ev.FirstTokenMs, "the console is told what the row records")
	assert.Greater(t, at, strings.Index(body, `"type":"stream_error"`), "it follows the event that says the stream broke off")
}

// A guardrail that refuses a translated stream withholds everything it held,
// the usage event and the [DONE] after it included — whichever way it refused:
// the stream ends with the guardrail's error and nothing of the playground's own.
func TestPlaygroundResponses_TranslatedStream_RefusedByGuardrailSendsNoUsageEvent(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		guard   func(t *testing.T) (*gorm.DB, *guardrail.GuardrailService)
		verdict string
	}{
		{"strict mode withholds the answer", func(t *testing.T) (*gorm.DB, *guardrail.GuardrailService) { return pgRespGuardSetup(t, "strict") }, "guardrail_blocked"},
		{"the check failed closed", func(t *testing.T) (*gorm.DB, *guardrail.GuardrailService) {
			return pgUsageDB(t), pgFailingGuardrailSvc(t, false)
		}, "guardrail_error"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, gs := tc.guard(t)
			h := pgRespGuardHandler(t, db, gs)

			w := pgRespGuardRequest(t, h, true)

			body := w.Body.String()
			require.Contains(t, body, tc.verdict)
			assert.NotContains(t, body, `"type":"usage"`, "nothing follows the verdict that ended the stream")
			assert.NotContains(t, body, `[DONE]`, "the stream is not closed as a complete one")
		})
	}
}

// A translated stream cut off by the strict buffer's cap ends the same way:
// with the guardrail's error and nothing of the playground's own after it.
func TestPlaygroundResponses_TranslatedStream_OverflowingTheStrictBufferSendsNoUsageEvent(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := pgCappedStrictGuardrail(t)
	h := pgRespGuardHandler(t, db, gs)

	w := pgRespGuardRequest(t, h, true)

	body := w.Body.String()
	require.Contains(t, body, "exceeds strict-mode guardrail buffer limit")
	assert.NotContains(t, body, `"type":"usage"`, "nothing follows the verdict that ended the stream")
	assert.NotContains(t, body, `[DONE]`, "the stream is still not closed as a complete one")
}

// pgCappedStrictGuardrail is an enabled strict-mode guardrail whose buffer
// holds a single event: the second one overflows it.
func pgCappedStrictGuardrail(t *testing.T) (*gorm.DB, *guardrail.GuardrailService) {
	t.Helper()
	db, gs := pgRespGuardSetup(t, "strict")
	if err := db.Exec("INSERT INTO system_settings VALUES ('guardrails_stream_strict_max_events','1')").Error; err != nil {
		t.Fatal(err)
	}
	gs.RefreshSettings(t.Context())
	return db, gs
}

// A relayed stream the guardrail ended is not told what the turn took either,
// whichever way the guardrail ended it: the console is not handed the stats of
// an answer it was not given, as the chat stream is not.
func TestPlaygroundResponses_NativeStreamsTheGuardrailEndedSendNoUsageEvent(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	const sse = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"native-fake","output":[]}}` + "\n\n" +
		"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"SECRET"}` + "\n\n"
	for _, tc := range []struct {
		name    string
		guard   func(t *testing.T) *guardrail.GuardrailService
		verdict string
	}{
		{"strict mode withholds the answer", func(t *testing.T) *guardrail.GuardrailService { _, gs := pgRespGuardSetup(t, "strict"); return gs }, "guardrail_blocked"},
		{"window mode ends the stream on the hit", func(t *testing.T) *guardrail.GuardrailService { _, gs := pgRespGuardSetup(t, "window"); return gs }, "guardrail_blocked"},
		{"the strict buffer overflowed", func(t *testing.T) *guardrail.GuardrailService { _, gs := pgCappedStrictGuardrail(t); return gs }, "exceeds strict-mode guardrail buffer limit"},
		{"the check failed closed", func(t *testing.T) *guardrail.GuardrailService { return pgFailingGuardrailSvc(t, false) }, "guardrail_error"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &pgRespNativeProvider{name: "native", sse: sse}
			h := pgNativeHandler(t, pgUsageDB(t), tc.guard(t), p)

			w := pgNativeRequest(t, h, true, nil)

			body := w.Body.String()
			require.Contains(t, body, tc.verdict)
			assert.NotContains(t, body, `"type":"usage"`, "nothing follows the verdict that ended the stream")
		})
	}
}

// A relayed stream that broke off — the upstream fell silent until the idle
// watchdog closed it, the stream ran past the whole-stream cap, or a line ran
// over the size limit — still tells the console what the turn took, after the
// relay's event that says how it ended. Not parallel: the stream settings are
// package state.
func TestPlaygroundResponses_NativeStreamThatBrokeOff_StillEndsWithAUsageEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hanging := func(ctx context.Context) io.ReadCloser { return &pgHangingBody{ctx: ctx, closed: make(chan struct{})} }
	for _, tc := range []struct {
		name string
		set  func()
		body func(ctx context.Context) io.ReadCloser
		how  string
	}{
		{"the upstream fell silent until the idle watchdog closed it", func() { provider.SetStreamIdleTimeout(150 * time.Millisecond) }, hanging, "upstream stream stalled"},
		{"the stream ran past the whole-stream cap", func() { service.SetStreamMaxDuration(200 * time.Millisecond) }, hanging, "stream exceeded maximum duration"},
		{"a line ran over the size limit", func() {}, func(context.Context) io.ReadCloser { return io.NopCloser(io.LimitReader(&pgEndlessReader{}, 8<<20)) }, "upstream stream line exceeds size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStreamSettings(t, tc.set)
			p := &pgHangingProvider{pgRespNativeProvider: pgRespNativeProvider{name: "native"}, body: tc.body}
			h := pgHangingHandler(t, pgUsageDB(t), nil, p)

			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- pgNativeRequest(t, h, true, nil) }()
			var w *httptest.ResponseRecorder
			select {
			case w = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler is still relaying a stream that should have been ended")
			}

			body := w.Body.String()
			require.Contains(t, body, tc.how)
			ev, at := playgroundResponsesUsageEvent(t, body)
			assert.Equal(t, "native", ev.Provider)
			assert.Equal(t, 0, ev.Output, "nothing was measured")
			assert.Nil(t, ev.FirstTokenMs, "the model wrote nothing")
			assert.Greater(t, at, strings.Index(body, `"type":"stream_error"`), "it follows the event that says how the stream ended")
		})
	}
}

// A client that left mid-stream is told nothing more — nobody is listening —
// and the relay stops pulling the upstream.
func TestPlaygroundResponses_NativeStreamTheClientLeft_SendsNoUsageEvent(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	const sse = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"native-fake","output":[]}}` + "\n\n" +
		"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"hello"}` + "\n\n" +
		"event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"native-fake","output":[]}}` + "\n\n"
	for _, tc := range []struct {
		name   string
		guard  func(t *testing.T) *guardrail.GuardrailService
		strict bool
	}{
		{"without a guardrail", func(*testing.T) *guardrail.GuardrailService { return nil }, false},
		{"under a window-mode guardrail", func(t *testing.T) *guardrail.GuardrailService { _, gs := pgRespGuardSetup(t, "window"); return gs }, false},
		// A strict buffer is checked after the client is gone: the check fails
		// closed on the cancelled context, or fails open and releases the buffer.
		{"under a strict-mode guardrail", func(t *testing.T) *guardrail.GuardrailService { _, gs := pgRespGuardSetup(t, "strict"); return gs }, true},
		{"under a strict-mode guardrail that fails open", func(t *testing.T) *guardrail.GuardrailService { return pgFailingGuardrailSvc(t, true) }, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The upstream cancels the request the moment it is asked: the client is gone before the stream relays.
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := &pgRespNativeProvider{name: "native", cancelFn: cancel, sse: sse}
			h := pgNativeHandler(t, pgUsageDB(t), tc.guard(t), p)

			w := pgNativeRequest(t, h, true, reqCtx)

			body := w.Body.String()
			assert.NotContains(t, body, `"delta":"hello"`, "the relay stopped pulling the upstream")
			if !tc.strict {
				assert.NotContains(t, body, `"type":"stream_error"`, "no event is written to a client that left")
			}
			assert.NotContains(t, body, `"type":"usage"`, "nor a usage event")
		})
	}
}
