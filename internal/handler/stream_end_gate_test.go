package handler

// A stream the route's output gate stops — incremental stream inspection,
// which GuardrailsRequest installs — says so on its row, on every protocol:
// the guardrail ended it. The gate fails the handler's writes and cancels the
// request, which reads exactly like a client that left.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gateRouter serves one streaming request behind GuardrailsRequest, with the
// guardrails on in the incremental stream mode. ctx is the client's request
// context (nil = the test's own).
func gateRouter(t *testing.T, gs *guardrail.GuardrailService, path, body string, handle gin.HandlerFunc, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 42}) })
	r.Use(middleware.GuardrailsRequest(gs, nil))
	r.POST(path, handle)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// gateSvc is the guardrail with one blocking keyword rule, inspecting streams
// as they are written.
func gateSvc(t *testing.T) *guardrail.GuardrailService {
	t.Helper()
	_, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("incremental")
	return gs
}

// leavingBetween has the client close the connection while the handler waits
// on the upstream's next frame: the request is cancelled a moment after the
// handler took the first one, so the next frame comes up for inspection on a
// request that is already cancelled.
func leavingBetween(t *testing.T, p *ledgerStreamProvider) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	p.leave = func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}
	return ctx
}

// gateStoppedFrames trip the keyword rule on the second frame, which carries
// text of its own: whether that text counts tells the refused frame's
// accounting apart. No usage frame follows — it is the upstream's last
// message, and the stream stopped before it.
var gateStoppedFrames = []domain.SSEChunk{
	deltaChunk(domain.OpenAIChunkDelta{Content: "hello "}, ""),
	deltaChunk(domain.OpenAIChunkDelta{Content: "the SECRET is out"}, ""),
	deltaChunk(domain.OpenAIChunkDelta{}, "stop"),
}

const gatePrompt = "a question long enough for the input estimate to count for something"

func TestChatStream_LedgerSaysTheOutputGateEndedTheStream(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	_, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("incremental")
	usageSvc, db := newUsageSvc(t)
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: usageSvc}
	p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "ledger"}, frames: gateStoppedFrames}

	body := `{"model":"synthetic","stream":true,"messages":[{"role":"user","content":"` + gatePrompt + `"}]}`
	w := gateRouter(t, gs, "/v1/chat/completions", body, func(c *gin.Context) {
		h.handleStream(c, retestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
			Messages: []domain.OpenAIMessage{{Role: "user", Content: gatePrompt}}}, nil, 0, time.Now(), "gate-test")
	}, nil)
	require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
	require.Contains(t, w.Body.String(), "guardrail_blocked", "the gate stopped the stream: %s", w.Body.String())

	row := oneUsageRow(t, db)
	assert.Equal(t, http.StatusOK, row.StatusCode)
	assert.Equal(t, model.StreamEndGuardrailStopped, row.StreamEnd, "the guardrail ended the stream")
	assert.True(t, row.GuardrailTriggered)
	// No usage frame arrived: the turn is estimated, as for any stream that
	// ended before it — and the frame the gate refused was generated too.
	assert.True(t, row.TokensEstimated, "an estimated turn says so")
	assert.Equal(t, service.EstimateChatInputTokens(&domain.OpenAIRequest{Messages: []domain.OpenAIMessage{{Role: "user", Content: gatePrompt}}}), row.InputTokens, "the input, as asked")
	assert.Equal(t, token.Estimate("hello the SECRET is out"), row.OutputTokens, "the output counts the frame the gate refused")
}

func TestMessagesStream_LedgerSaysTheOutputGateEndedTheStream(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	_, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("incremental")
	p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "fake"}, frames: gateStoppedFrames}
	h, db := newMessagesVerdictHandler(t, p)
	h.guardrailSvc = gs

	w := gateRouter(t, gs, "/v1/messages", `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"`+gatePrompt+`"}]}`, h.HandleMessages, nil)
	require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
	require.Contains(t, w.Body.String(), "guardrail_blocked", "the gate stopped the stream: %s", w.Body.String())

	row := oneUsageRow(t, db)
	assert.Equal(t, model.StreamEndGuardrailStopped, row.StreamEnd, "the guardrail ended the stream")
	assert.True(t, row.GuardrailTriggered)
}

func TestResponsesTranslatedStream_LedgerSaysTheOutputGateEndedTheStream(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	_, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("incremental")
	translated := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "short"}, frames: gateStoppedFrames}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "short", prov: translated, weight: 1})
	f.h.guardrailSvc = gs

	w := gateRouter(t, gs, "/v1/responses", `{"model":"test-model","input":"`+gatePrompt+`","stream":true}`, f.h.HandleResponses, nil)
	require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
	require.Contains(t, w.Body.String(), "guardrail_blocked", "the gate stopped the stream: %s", w.Body.String())

	row := oneUsageRow(t, f.db)
	assert.Equal(t, model.StreamEndGuardrailStopped, row.StreamEnd, "the guardrail ended the stream")
	assert.True(t, row.GuardrailTriggered)
}

// The gate's signal must not read a client that left as the gate's doing, on
// any protocol — not even when the departure shows up as a request that is
// already cancelled by the time the next frame comes up for inspection (the
// gate reports that as a failure of its own too). The stream broke; the
// guardrail decided nothing.
func TestStreams_LedgerDoesNotReadAClientThatLeftAsTheGate(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	// A clean answer in two frames, and no terminal marker: the stream never
	// gets that far.
	frames := []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{Content: "hello "}, ""),
		deltaChunk(domain.OpenAIChunkDelta{Content: "there friend"}, ""),
	}
	const chatBody = `{"model":"synthetic","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	const msgBody = `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	const respBody = `{"model":"test-model","input":"hi","stream":true}`

	t.Run("chat", func(t *testing.T) {
		gs := gateSvc(t)
		usageSvc, db := newUsageSvc(t)
		h := &OpenAIHandler{guardrailSvc: gs, usageSvc: usageSvc}
		p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "ledger"}, frames: frames, cut: true}
		ctx := leavingBetween(t, p)

		w := gateRouter(t, gs, "/v1/chat/completions", chatBody, func(c *gin.Context) {
			h.handleStream(c, retestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
				Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "gate-test")
		}, ctx)
		require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
		require.NotContains(t, w.Body.String(), "guardrail", "nothing tripped the rule: %s", w.Body.String())
		assert.Equal(t, model.StreamEndClientDisconnected, oneUsageRow(t, db).StreamEnd, "the client ended the stream, not the gate")
	})
	t.Run("messages", func(t *testing.T) {
		gs := gateSvc(t)
		p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "fake"}, frames: frames, cut: true}
		ctx := leavingBetween(t, p)
		h, db := newMessagesVerdictHandler(t, p)
		h.guardrailSvc = gs

		w := gateRouter(t, gs, "/v1/messages", msgBody, h.HandleMessages, ctx)
		require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
		require.NotContains(t, w.Body.String(), "guardrail", "nothing tripped the rule: %s", w.Body.String())
		assert.Equal(t, model.StreamEndClientDisconnected, oneUsageRow(t, db).StreamEnd, "the client ended the stream, not the gate")
	})
	t.Run("responses, translated", func(t *testing.T) {
		gs := gateSvc(t)
		translated := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "short"}, frames: frames, cut: true}
		ctx := leavingBetween(t, translated)
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "short", prov: translated, weight: 1})
		f.h.guardrailSvc = gs

		w := gateRouter(t, gs, "/v1/responses", respBody, f.h.HandleResponses, ctx)
		require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
		require.NotContains(t, w.Body.String(), "guardrail", "nothing tripped the rule: %s", w.Body.String())
		assert.Equal(t, model.StreamEndClientDisconnected, oneUsageRow(t, f.db).StreamEnd, "the client ended the stream, not the gate")
	})
}
