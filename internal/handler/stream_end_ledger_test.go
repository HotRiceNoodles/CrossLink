package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The usage row of a stream request says how the stream ended and whether its
// tokens are the gateway's estimate (usage_logs.stream_end / tokens_estimated).
// A 200 row whose stream broke off, was abandoned by the client or was ended
// by the output guardrail used to look exactly like the row of a whole answer,
// and an estimated row like a measured one — on every protocol.

func TestStreamEndOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		terminal  bool
		guardrail bool
		gone      bool
		want      string
	}{
		{"a whole answer", true, false, false, model.StreamEndCompleted},
		{"cut by the upstream", false, false, false, model.StreamEndInterrupted},
		{"the client left", false, false, true, model.StreamEndClientDisconnected},
		{"ended by the guardrail", false, true, false, model.StreamEndGuardrailStopped},
		{"the guardrail's verdict outranks a client that left afterwards", false, true, true, model.StreamEndGuardrailStopped},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, streamEndOf(tc.terminal, tc.guardrail, tc.gone))
		})
	}
}

// ledgerStreamProvider is an upstream that answers a non-stream request with
// resp and streams a fixed list of frames.
type ledgerStreamProvider struct {
	fakeNonStreamProvider
	frames []domain.SSEChunk
	// cut closes the stream without its terminal marker: the upstream cut it.
	cut bool
	// leave is called once the leaveAt-th frame is on its way (the first one
	// by default) — the client goes away while the upstream is still
	// generating.
	leave   func()
	leaveAt int
	// hold keeps the stream open after its frames until it is released: the
	// upstream is silent, not done.
	hold <-chan struct{}
}

func (p *ledgerStreamProvider) StreamChat(ctx context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk)
	go func() {
	frames:
		for i, f := range p.frames {
			select {
			case ch <- f:
			case <-ctx.Done():
				break frames
			}
			if i == p.leaveAt && p.leave != nil {
				p.leave()
			}
		}
		if !p.cut {
			select {
			case ch <- domain.SSEChunk{Done: true}:
			case <-ctx.Done():
			}
		}
		if p.hold != nil {
			<-p.hold
		}
		close(ch)
	}()
	return ch, nil
}

// usageFinishChunk ends a stream the way an OpenAI upstream does when it was
// asked for its usage: the finish frame carries it.
func usageFinishChunk() domain.SSEChunk {
	finish := deltaChunk(domain.OpenAIChunkDelta{}, "stop")
	finish.Chunk.Usage = &domain.OpenAIChunkUsage{PromptTokens: 9, CompletionTokens: 5, TotalTokens: 14}
	return finish
}

var (
	ledgerUsageFrames = []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: "hello"}, ""), usageFinishChunk()}
	ledgerPlainFrames = []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: "hello"}, ""), deltaChunk(domain.OpenAIChunkDelta{}, "stop")}
	ledgerCutFrames   = []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: "half a sen"}, "")}
)

// goneWriter is a client that stopped reading: the first write goes out, every
// one after it fails, as a write to a closed connection does.
type goneWriter struct {
	http.ResponseWriter
	writes int
}

func (w *goneWriter) Write(p []byte) (int, error) {
	if w.writes++; w.writes > 1 {
		return 0, errors.New("write tcp 127.0.0.1:1->127.0.0.1:2: write: broken pipe")
	}
	return w.ResponseWriter.Write(p)
}

func (w *goneWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

// leavingRequest returns a request context that is cancelled once the upstream
// has sent its first frame: the client closed the connection.
func leavingRequest(t *testing.T, p *ledgerStreamProvider) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	p.leave = cancel
	return ctx
}

func oneUsageRow(t *testing.T, db *gorm.DB) model.UsageLog {
	t.Helper()
	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1, "exactly one usage row per request")
	return rows[0]
}

func assertLedgerRow(t *testing.T, row model.UsageLog, streamEnd string, estimated bool) {
	t.Helper()
	assert.Equal(t, http.StatusOK, row.StatusCode)
	assert.Equal(t, streamEnd, row.StreamEnd, "usage_logs.stream_end")
	assert.Equal(t, estimated, row.TokensEstimated, "usage_logs.tokens_estimated")
}

// streamCases is how a stream can end, in the terms the handlers see it.
type streamCases []struct {
	name       string
	frames     []domain.SSEChunk
	cut        bool
	clientLeft bool // the connection is closed while the upstream is still generating
	writeFails bool // a write to the client fails
	streamEnd  string
	estimated  bool
}

func defaultStreamCases() streamCases {
	return streamCases{
		{"a whole answer, usage reported", ledgerUsageFrames, false, false, false, model.StreamEndCompleted, false},
		{"a whole answer, no usage frame", ledgerPlainFrames, false, false, false, model.StreamEndCompleted, true},
		{"cut after the usage frame", ledgerUsageFrames, true, false, false, model.StreamEndInterrupted, false},
		{"cut before anything was reported", ledgerCutFrames, true, false, false, model.StreamEndInterrupted, true},
		{"the client closed the connection", ledgerPlainFrames, true, true, false, model.StreamEndClientDisconnected, true},
		{"a write to the client failed", ledgerPlainFrames, false, false, true, model.StreamEndClientDisconnected, true},
	}
}

// answerWithoutUsage is a non-stream answer saying "ok", with the usage the
// upstream reported (nil = none).
func answerSayingOK(usage *domain.OpenAIUsage) *domain.OpenAIResponse {
	resp := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}
	if usage != nil {
		resp.Usage = *usage
	}
	return resp
}

// --- /v1/chat/completions ---

func postChatStream(t *testing.T, db *gorm.DB, h *OpenAIHandler, p provider.Provider, w http.ResponseWriter, ctx context.Context) model.UsageLog {
	t.Helper()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	h.handleStream(c, retestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "ledger-test")
	return oneUsageRow(t, db)
}

func TestChatStream_LedgerSaysHowTheStreamEnded(t *testing.T) {
	t.Parallel()
	for _, tc := range defaultStreamCases() {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gin.SetMode(gin.TestMode)
			usageSvc, db := newUsageSvc(t)
			h := &OpenAIHandler{usageSvc: usageSvc}
			p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "ledger"}, frames: tc.frames, cut: tc.cut}
			ctx := t.Context()
			if tc.clientLeft {
				ctx = leavingRequest(t, p)
			}
			w := http.ResponseWriter(httptest.NewRecorder())
			if tc.writeFails {
				w = &goneWriter{ResponseWriter: httptest.NewRecorder()}
			}
			assertLedgerRow(t, postChatStream(t, db, h, p, w, ctx), tc.streamEnd, tc.estimated)
		})
	}
}

// secretStream frames carry a word the strict output guardrail refuses.
var secretFrames = []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: "SECRET"}, ""), deltaChunk(domain.OpenAIChunkDelta{}, "stop")}

func TestChatStream_LedgerSaysTheGuardrailEndedTheStream(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("strict")
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "ledger"}, frames: secretFrames}

	row := postChatStream(t, db, h, p, httptest.NewRecorder(), t.Context())
	assertLedgerRow(t, row, model.StreamEndGuardrailStopped, true)
	assert.True(t, row.GuardrailTriggered, "the rule is on the row as on any refused answer")
}

func TestChatNonStream_LedgerMarksAnEstimate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		usage     *domain.OpenAIUsage
		estimated bool
	}{
		{"usage reported", &domain.OpenAIUsage{PromptTokens: 9, CompletionTokens: 5}, false},
		{"no usage in the answer", nil, true},
		{"only the prompt is reported", &domain.OpenAIUsage{PromptTokens: 9}, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gin.SetMode(gin.TestMode)
			usageSvc, db := newUsageSvc(t)
			h := &OpenAIHandler{usageSvc: usageSvc}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			h.handleNonStream(c, retestRoutes(&fakeNonStreamProvider{name: "ledger", resp: answerSayingOK(tc.usage)}), &domain.OpenAIRequest{Model: "synthetic",
				Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "ledger-test")

			assertLedgerRow(t, oneUsageRow(t, db), "", tc.estimated)
		})
	}
}

// --- /v1/messages ---

func postMessagesTo(h *AnthropicHandler, w http.ResponseWriter, ctx context.Context) {
	body := `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	h.HandleMessages(c)
}

func TestMessagesStream_LedgerSaysHowTheStreamEnded(t *testing.T) {
	t.Parallel()
	for _, tc := range defaultStreamCases() {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gin.SetMode(gin.TestMode)
			p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "fake"}, frames: tc.frames, cut: tc.cut}
			h, db := newMessagesVerdictHandler(t, p)
			ctx := t.Context()
			if tc.clientLeft {
				ctx = leavingRequest(t, p)
			}
			rec := httptest.NewRecorder()
			w := http.ResponseWriter(rec)
			if tc.writeFails {
				w = &goneWriter{ResponseWriter: rec}
			}

			postMessagesTo(h, w, ctx)
			assertLedgerRow(t, oneUsageRow(t, db), tc.streamEnd, tc.estimated)
			if tc.cut && len(tc.frames) == 1 {
				// The cut stream is closed out for the client like a whole one
				// is — an error event, then message_stop — which is why the row
				// has to say what it was.
				assert.Contains(t, rec.Body.String(), `"type":"stream_interrupted"`, "the client is told the stream broke off")
				assert.Contains(t, rec.Body.String(), "event: message_stop", "and the stream is closed for it")
			}
		})
	}
}

func TestMessagesStream_LedgerSaysTheGuardrailEndedTheStream(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	_, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("strict")
	p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "fake"}, frames: secretFrames}
	h, db := newMessagesVerdictHandler(t, p)
	h.guardrailSvc = gs

	postMessagesTo(h, httptest.NewRecorder(), t.Context())
	row := oneUsageRow(t, db)
	assertLedgerRow(t, row, model.StreamEndGuardrailStopped, true)
	assert.True(t, row.GuardrailTriggered)
}

func TestMessagesNonStream_LedgerMarksAnEstimate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		usage     *domain.OpenAIUsage
		estimated bool
	}{
		{"usage reported", &domain.OpenAIUsage{PromptTokens: 9, CompletionTokens: 5}, false},
		{"no usage in the answer", nil, true},
		{"only the prompt is reported", &domain.OpenAIUsage{PromptTokens: 9}, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, db := newMessagesVerdictHandler(t, &fakeNonStreamProvider{name: "fake", resp: answerSayingOK(tc.usage)})

			w := postMessagesVerdict(h, false)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assertLedgerRow(t, oneUsageRow(t, db), "", tc.estimated)
		})
	}
}

// --- /v1/responses ---

// serveStream routes one streaming /v1/responses request through the fixture's
// handler, to a writer and under a context of the test's choosing.
func (f *responsesRefusalFixture) serveStream(w http.ResponseWriter, ctx context.Context) {
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"test-model","input":"hello","stream":true}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
}

// passthroughFixture serves /v1/responses over one passthrough upstream whose
// stream body is body.
func passthroughFixture(t *testing.T, body string) *responsesRefusalFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	up := &responsesScriptedProvider{name: "raw"}
	up.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return io.NopCloser(strings.NewReader(body)), http.StatusOK, nil, nil
	}
	return newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})
}

func TestResponsesPassthroughStream_LedgerSaysHowTheStreamEnded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		body       string
		writeFails bool
		streamEnd  string
		estimated  bool
	}{
		{"a whole answer", rawOpening + rawDelta + rawDone, false, model.StreamEndCompleted, false},
		{"cut after a delta", rawOpening + rawDelta, false, model.StreamEndInterrupted, true},
		{"ended by the upstream's own error frame", rawOpening + rawFailure, false, model.StreamEndCompleted, true},
		{"a write to the client failed", rawOpening + rawDelta + rawDone, true, model.StreamEndClientDisconnected, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := passthroughFixture(t, tc.body)

			w := http.ResponseWriter(httptest.NewRecorder())
			if tc.writeFails {
				w = &goneWriter{ResponseWriter: httptest.NewRecorder()}
			}
			f.serveStream(w, t.Context())
			// The stream the upstream ends itself — by response.completed, or by
			// an error event of its own — reached its terminal event: it is the
			// upstream's answer, relayed as it came, not a stream that broke off.
			assertLedgerRow(t, oneUsageRow(t, f.db), tc.streamEnd, tc.estimated)
		})
	}
}

func TestResponsesTranslatedStream_LedgerSaysHowTheStreamEnded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		done       bool
		clientLeft bool
		streamEnd  string
		estimated  bool
	}{
		{"a whole answer", true, false, model.StreamEndCompleted, false},
		{"the upstream's body ends before the finish", false, false, model.StreamEndInterrupted, true},
		{"the client closed the connection", false, true, model.StreamEndClientDisconnected, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gin.SetMode(gin.TestMode)
			var p provider.Provider = &responsesShortStream{name: "short", done: tc.done}
			ctx := t.Context()
			if tc.clientLeft {
				leaving := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "short"},
					frames: []domain.SSEChunk{ledgerCutFrames[0], deltaChunk(domain.OpenAIChunkDelta{Content: "tence"}, "")}, cut: true}
				p, ctx = leaving, leavingRequest(t, leaving)
			}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "short", prov: p, weight: 1})

			f.serveStream(httptest.NewRecorder(), ctx)
			assertLedgerRow(t, oneUsageRow(t, f.db), tc.streamEnd, tc.estimated)
		})
	}
}

func TestResponsesStream_LedgerSaysTheGuardrailEndedTheStream(t *testing.T) {
	t.Parallel()
	rawSecret := rawOpening + "event: response.output_text.delta\ndata: " +
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"SECRET"}` + "\n\n" + rawDone
	translated := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "short"}, frames: secretFrames}

	// A refused stream is booked like a delivered one: what the upstream
	// generated, it billed. On the passthrough lane the terminal event went by
	// before the verdict and carries the usage; on the translated lane nothing
	// reported any, and the turn is estimated.
	t.Run("passthrough", func(t *testing.T) {
		t.Parallel()
		f := passthroughFixture(t, rawSecret)
		f.h.guardrailSvc = codexResponsesService(t, false)
		f.serveStream(httptest.NewRecorder(), t.Context())
		row := oneUsageRow(t, f.db)
		assertLedgerRow(t, row, model.StreamEndGuardrailStopped, false)
		assert.True(t, row.GuardrailTriggered)
	})
	t.Run("translated", func(t *testing.T) {
		t.Parallel()
		gin.SetMode(gin.TestMode)
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "short", prov: translated, weight: 1})
		f.h.guardrailSvc = codexResponsesService(t, false)
		f.serveStream(httptest.NewRecorder(), t.Context())
		row := oneUsageRow(t, f.db)
		assertLedgerRow(t, row, model.StreamEndGuardrailStopped, true)
		assert.True(t, row.GuardrailTriggered)
	})
}

func TestResponsesNonStream_LedgerMarksAnEstimate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		body      string
		estimated bool
	}{
		{"usage in the answer", `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`, false},
		{"no usage in the answer", `{"id":"resp_1","object":"response","status":"completed","output":[]}`, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gin.SetMode(gin.TestMode)
			up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: http.StatusOK, body: tc.body}}}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})

			w := f.postBody(t, `{"model":"test-model","input":"hello"}`)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assertLedgerRow(t, oneUsageRow(t, f.db), "", tc.estimated)
		})
	}
}

// The markers ride the disk spool with the entry: a line replayed after a
// crash carries them, and a line written before they existed reads as none —
// that row is not said to have broken off or to be an estimate.
func TestUsageSpool_StreamEndMarkersThroughReplay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	spool := NewUsageSpool(dir, 1<<20)
	t.Cleanup(spool.Close)
	if spool == nil {
		t.Fatal("spool not armed")
	}
	legacy, err := json.Marshal(map[string]any{"EventID": "legacy-1", "RouteType": "openai", "StatusCode": 200})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "usage-spill.jsonl"), append(legacy, '\n'), 0o644))
	require.True(t, spool.Write(&service.UsageEntry{EventID: "se-1", RouteType: "openai", StatusCode: 200,
		StreamEnd: model.StreamEndInterrupted, TokensEstimated: true}), "spool write failed")

	replayed := map[string]*service.UsageEntry{}
	flushed := spool.Replay(perRow(func(e *service.UsageEntry) error { replayed[e.EventID] = e; return nil }), 10)
	require.Equal(t, 2, flushed)
	require.Contains(t, replayed, "legacy-1")
	require.Contains(t, replayed, "se-1")
	assert.Equal(t, model.StreamEndInterrupted, replayed["se-1"].StreamEnd)
	assert.True(t, replayed["se-1"].TokensEstimated)
	assert.Empty(t, replayed["legacy-1"].StreamEnd)
	assert.False(t, replayed["legacy-1"].TokensEstimated)
}
