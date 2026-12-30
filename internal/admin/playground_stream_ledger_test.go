package admin

// Every playground stream's row says how the stream ended, as the gateway's
// rows do — whole, cut by the upstream, abandoned by the client, or ended by
// the guardrail — and a turn the upstream's usage frame never arrived for is
// estimated and marked, instead of booked at nothing or at its output alone.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The request's message: long enough for the input estimate to count.
const pgLedgerPrompt = "please tell me a long story about the billing ledger"

var pgLedgerInEstimate = token.Estimate(pgLedgerPrompt)

// pgChatStream posts one playground chat stream, under the context of the
// caller's choosing (nil = the request's own).
func pgChatStream(h *PlaygroundHandler, ctx context.Context) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/stream",
		strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"`+pgLedgerPrompt+`"}]}`))
	if ctx != nil {
		c.Request = c.Request.WithContext(ctx)
	}
	c.Set("org_id", int64(7))
	h.StreamChat(c)
	return w
}

// leavingContext is a request context with its cancel in the test's hand: the
// client closes the connection.
func leavingContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return ctx, cancel
}

func TestPlayground_ChatStream_SaysHowTheStreamEnded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const answer = "hello there friend"
	for _, tc := range []struct {
		name      string
		frames    []domain.SSEChunk
		leaving   bool
		wantEnd   string
		estimated bool
		wantIn    int
		wantOut   int
	}{
		{"a whole answer, usage reported", []domain.SSEChunk{pgUsageFrame(1000, 50), pgDelta(answer)}, false, model.StreamEndCompleted, false, 1000, 50},
		{"cut by the upstream, usage reported", []domain.SSEChunk{pgUsageFrame(1000, 50), pgDelta(answer)}, false, model.StreamEndInterrupted, false, 1000, 50},
		{"a whole answer, no usage frame", []domain.SSEChunk{pgDelta(answer)}, false, model.StreamEndCompleted, true, pgLedgerInEstimate, token.Estimate(answer)},
		{"cut by the upstream before its usage frame", []domain.SSEChunk{pgDelta(answer)}, false, model.StreamEndInterrupted, true, pgLedgerInEstimate, token.Estimate(answer)},
		{"the client went away, usage reported", []domain.SSEChunk{pgUsageFrame(1000, 50), pgDelta(answer), pgDelta(" and more")}, true, model.StreamEndClientDisconnected, false, 1000, 50},
		{"the client went away before its usage frame", []domain.SSEChunk{pgDelta(answer), pgDelta(" and more")}, true, model.StreamEndClientDisconnected, true, pgLedgerInEstimate, token.Estimate(answer)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cut := tc.leaving || strings.HasPrefix(tc.name, "cut")
			db, gs := pgRespGuardSetup(t, "window")
			p := &pgFramesProvider{pgStreamProvider: pgStreamProvider{name: "fake"}, frames: tc.frames, cut: cut}
			h := pgChatHandler(t, db, gs, p)
			var ctx context.Context
			if tc.leaving {
				ctx, p.leave = leavingContext(t)
			}

			w := pgChatStream(h, ctx)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			assert.Equal(t, http.StatusOK, row.StatusCode)
			assert.Equal(t, tc.wantEnd, row.StreamEnd, "the row says how the stream ended")
			assert.Equal(t, tc.estimated, row.TokensEstimated, "an estimated turn says so")
			assert.Equal(t, tc.wantIn, row.InputTokens, "input tokens")
			assert.Equal(t, tc.wantOut, row.OutputTokens, "output tokens")
			// The turn is priced like any other — on what was reported, or on the estimate.
			assert.InDelta(t, (float64(tc.wantIn)*0.01+float64(tc.wantOut)*0.03)/1000, row.Cost, 1e-12)
		})
	}
}

// A chat stream the handler's own guard refuses (window or strict stream mode)
// is booked on the same terms as one the output gate stops: the turn on the
// row, estimated where the upstream's usage frame never arrived, and marked.
func TestPlayground_ChatStream_RefusedByTheHandler_BooksAnEstimatedTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const answer = "the SECRET is out"
	for _, mode := range []string{"window", "strict"} {
		t.Run(mode, func(t *testing.T) {
			db, gs := pgRespGuardSetup(t, mode)
			h := pgChatHandler(t, db, gs, &pgFramesProvider{pgStreamProvider: pgStreamProvider{name: "fake"}, frames: []domain.SSEChunk{pgDelta(answer)}})

			w := pgChatStream(h, nil)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.Contains(t, w.Body.String(), "guardrail_blocked", "the guard refused the answer: %s", w.Body.String())

			row := playgroundRowOf(t, db)
			assert.Equal(t, model.StreamEndGuardrailStopped, row.StreamEnd)
			assert.True(t, row.TokensEstimated, "no usage frame arrived: the turn is an estimate and says so")
			assert.Equal(t, pgLedgerInEstimate, row.InputTokens)
			assert.Equal(t, token.Estimate(answer), row.OutputTokens)
			assert.InDelta(t, (float64(pgLedgerInEstimate)*0.01+float64(token.Estimate(answer))*0.03)/1000, row.Cost, 1e-12)
		})
	}
}

// pgNativeStreamHandler is the playground's Responses handler over one
// relay-capable mapping at 0.01 / 0.03.
func pgNativeStreamHandler(t *testing.T, db *gorm.DB, gs *guardrail.GuardrailService, p provider.Provider) *PlaygroundHandler {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("native", p)
	resolver := router.NewResolver(reg, &pgPricedNativeModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)
}

func TestPlayground_ResponsesStream_SaysHowTheStreamEnded(t *testing.T) {
	const answer = "hello there friend"
	const sseOpening = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	const sseDelta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"hello there friend"}` + "\n\n"
	const sseCompleted = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],"usage":{"input_tokens":12,"output_tokens":4}}}` + "\n\n"
	// The request's input as the console sends it: `"hi"`.
	const inEstimate = 1

	for _, tc := range []struct {
		name      string
		relayed   bool
		frames    []domain.SSEChunk // the translated upstream's chat frames
		sse       string            // the relayed upstream's Responses stream
		leaving   bool
		wantEnd   string
		estimated bool
		wantIn    int
		wantOut   int
	}{
		{"translated, a whole answer, usage reported", false, []domain.SSEChunk{pgDelta(answer), pgUsageFrame(1000, 50)}, "", false, model.StreamEndCompleted, false, 1000, 50},
		{"translated, a whole answer, no usage frame", false, []domain.SSEChunk{pgDelta(answer)}, "", false, model.StreamEndCompleted, true, inEstimate, token.Estimate(answer)},
		{"translated, cut by the upstream", false, []domain.SSEChunk{pgUsageFrame(1000, 50), pgDelta(answer)}, "", false, model.StreamEndInterrupted, false, 1000, 50},
		// The frame after the client left never reaches the loop: the turn is what it saw.
		{"translated, the client went away", false, []domain.SSEChunk{pgDelta(answer), pgDelta(" and more")}, "", true, model.StreamEndClientDisconnected, true, inEstimate, token.Estimate(answer)},
		{"relayed, a whole answer, usage reported", true, nil, sseOpening + sseDelta + sseCompleted, false, model.StreamEndCompleted, false, 12, 4},
		{"relayed, cut by the upstream", true, nil, sseOpening + sseDelta, false, model.StreamEndInterrupted, true, inEstimate, token.Estimate(answer)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, gs := pgRespGuardSetup(t, "window")
			var h *PlaygroundHandler
			p := &pgFramesProvider{pgStreamProvider: pgStreamProvider{name: "fake"}, frames: tc.frames, cut: strings.Contains(tc.name, "cut")}
			if tc.relayed {
				h = pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", sse: tc.sse})
			} else {
				h = pgChatHandler(t, db, gs, p)
			}
			r, budgetSvc := pgBookedResponsesRouter(t, gs, h)
			modelName := "test-model"
			if tc.relayed {
				modelName = "native-model"
			}
			before, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)

			req := httptest.NewRequest(http.MethodPost, "/admin/api/playground/responses",
				strings.NewReader(`{"model":"`+modelName+`","input":"hi","stream":true}`))
			if tc.leaving {
				ctx, cancel := leavingContext(t)
				p.leave = cancel
				req = req.WithContext(ctx)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			assert.Equal(t, http.StatusOK, row.StatusCode)
			assert.Equal(t, tc.wantEnd, row.StreamEnd, "the row says how the stream ended")
			assert.Equal(t, tc.estimated, row.TokensEstimated, "an estimated turn says so")
			assert.Equal(t, tc.wantIn, row.InputTokens, "input tokens")
			assert.Equal(t, tc.wantOut, row.OutputTokens, "output tokens")
			wantCost := (float64(tc.wantIn)*0.01 + float64(tc.wantOut)*0.03) / 1000
			assert.InDelta(t, wantCost, row.Cost, 1e-12, "the turn is priced like any other")
			after, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)
			assert.InDelta(t, wantCost, after-before, 1e-9, "the organization budget is charged what the row says")
		})
	}
}

// pgWaitingBody is a relay-capable upstream's stream that sends its opening
// events and then falls silent — until the client goes away: leave is called
// once the relay is waiting on the upstream, and what ends the read is the
// cancelled request. No write fails; that is how a relayed body behaves when
// the client leaves.
type pgWaitingBody struct {
	opening string
	ctx     context.Context // the upstream call's context
	leave   func()
	sent    bool
}

func (b *pgWaitingBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, b.opening), nil
	}
	go func() {
		time.Sleep(5 * time.Millisecond)
		b.leave()
	}()
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}
func (b *pgWaitingBody) Close() error { return nil }

// pgWaitingNativeProvider answers with pgWaitingBody.
type pgWaitingNativeProvider struct {
	pgRespNativeProvider
	leave func()
}

func (p *pgWaitingNativeProvider) Responses(ctx context.Context, _ []byte, _ string) (io.ReadCloser, int, error) {
	return &pgWaitingBody{opening: p.sse, ctx: ctx, leave: p.leave}, 200, nil
}

// A client that walks out on a relayed stream while the relay waits on the
// upstream leaves no failed write behind: what ends the upstream's read is the
// cancelled request. The stream is over for that reason alone, and the row says
// so and books the turn. It used to read as the guardrail's doing: the
// end-check, run on the cancelled request, failed closed.
func TestPlayground_RelayedStream_ClientLeftWhileWaitingIsNotTheGuardrail(t *testing.T) {
	const answer = "hello there friend"
	const sseOpening = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	const sseDelta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"` + answer + `"}` + "\n\n"

	db, gs := pgRespGuardSetup(t, "window")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	h := pgNativeStreamHandler(t, db, gs, &pgWaitingNativeProvider{pgRespNativeProvider: pgRespNativeProvider{name: "native", sse: sseOpening + sseDelta}, leave: cancel})
	r, budgetSvc := pgBookedResponsesRouter(t, gs, h)
	before, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/api/playground/responses",
		strings.NewReader(`{"model":"native-model","input":"hi","stream":true}`)).WithContext(ctx))

	row := playgroundRowOf(t, db)
	assert.Equal(t, http.StatusOK, row.StatusCode)
	assert.Equal(t, model.StreamEndClientDisconnected, row.StreamEnd, "the client ended the stream, not the guardrail")
	assert.False(t, row.GuardrailTriggered, "no rule decided anything")
	assert.True(t, row.TokensEstimated, "no usage event arrived: the turn is an estimate and says so")
	// The input as the console sends it is the JSON string `"hi"`: one token.
	assert.Equal(t, 1, row.InputTokens)
	assert.Equal(t, token.Estimate(answer), row.OutputTokens)
	assert.InDelta(t, (0.01+float64(token.Estimate(answer))*0.03)/1000, row.Cost, 1e-12)
	after, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)
	assert.InDelta(t, row.Cost, after-before, 1e-9, "the organization budget is charged what the row says")
}

// Under strict inspection the output guardrail's wrapper holds every frame back
// until one check at the end. A client that gives up first cancels the request,
// and the wrapper drops what it holds — the usage frame among it, the
// upstream's last. The upstream generated and billed that output all the same:
// the turn is booked on what the wrapper saw, its reported usage first and an
// estimate otherwise, as the gateway's chat stream books it.
func TestPlayground_ChatStream_StrictInspectionClientGaveUp_BooksWhatTheGuardrailHeld(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const held = "hello there, friend"
	for _, tc := range []struct {
		name      string
		frames    []domain.SSEChunk
		in, out   int
		estimated bool
	}{
		{"no usage frame arrived", []domain.SSEChunk{pgDelta(held)}, 0, token.Estimate(held), true},
		{"the usage frame arrived, held with the rest", []domain.SSEChunk{pgDelta(held), pgUsageFrame(1000, 50)}, 1000, 50, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, gs := pgRespGuardSetup(t, "strict")
			hold := make(chan struct{})
			t.Cleanup(func() { close(hold) })
			// The frames are all in the wrapper's hands; the stream stays open.
			h := pgChatHandler(t, db, gs, &pgFramesProvider{pgStreamProvider: pgStreamProvider{name: "fake"}, frames: tc.frames, cut: true, hold: hold})
			ctx, cancel := leavingContext(t)
			// The client gives up while the guardrail is still holding the answer.
			timer := time.AfterFunc(30*time.Millisecond, cancel)
			t.Cleanup(func() { timer.Stop() })

			w := pgChatStream(h, ctx)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.NotContains(t, w.Body.String(), held, "nothing was released before a verdict")

			row := playgroundRowOf(t, db)
			assert.Equal(t, model.StreamEndClientDisconnected, row.StreamEnd)
			in := tc.in
			if in == 0 {
				in = pgLedgerInEstimate
			}
			assert.Equal(t, in, row.InputTokens)
			assert.Equal(t, tc.out, row.OutputTokens, "the output the guardrail held was generated all the same")
			assert.Equal(t, tc.estimated, row.TokensEstimated, "the upstream's usage is booked as reported; an estimate says so")
			assert.InDelta(t, (float64(in)*0.01+float64(tc.out)*0.03)/1000, row.Cost, 1e-12)
		})
	}
}

// Strict mode holds the relayed events back until one check at the end, and a
// stream the upstream cuts never gets there. What the relay held is what the
// upstream produced all the same: the turn is estimated on it, as a window-mode
// one is estimated on what went through.
func TestPlayground_RelayedStream_CutInStrictMode_IsEstimatedOnWhatWasHeld(t *testing.T) {
	const answer = "hello there friend"
	const sseOpening = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	const sseDelta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"` + answer + `"}` + "\n\n"

	db, gs := pgRespGuardSetup(t, "strict")
	h := pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", sse: sseOpening + sseDelta})
	r, budgetSvc := pgBookedResponsesRouter(t, gs, h)
	before, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/api/playground/responses",
		strings.NewReader(`{"model":"native-model","input":"hi","stream":true}`)))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	row := playgroundRowOf(t, db)
	assert.Equal(t, model.StreamEndInterrupted, row.StreamEnd)
	assert.True(t, row.TokensEstimated, "no usage event arrived: the turn is an estimate and says so")
	assert.Equal(t, token.Estimate(answer), row.OutputTokens, "the output, from the text the relay held")
	assert.InDelta(t, (0.01+float64(token.Estimate(answer))*0.03)/1000, row.Cost, 1e-12)
	after, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)
	assert.InDelta(t, row.Cost, after-before, 1e-9, "the organization budget is charged what the row says")
}

// pgNoUsageProvider answers with text and no usage at all.
type pgNoUsageProvider struct{ pgStreamProvider }

const pgNoUsageAnswer = "all good, here is a fairly long answer for the estimate"

func (p *pgNoUsageProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: pgNoUsageAnswer}}},
	}, nil
}

// pgZeroUsageProvider is pgNoUsageProvider with a usage frame of zeros: the
// upstream reported, and reported nothing.
type pgZeroUsageProvider struct{ pgNoUsageProvider }

func (p *pgZeroUsageProvider) Chat(ctx context.Context, req *domain.OpenAIRequest, key string) (*domain.OpenAIResponse, error) {
	resp, err := p.pgNoUsageProvider.Chat(ctx, req, key)
	resp.Usage = domain.OpenAIUsage{}
	return resp, err
}

// pgRelayedAnswer is a relay-capable upstream's completed answer, with the
// usage object of the caller's choosing appended ("" = none).
func pgRelayedAnswer(usage string) string {
	return `{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + pgNoUsageAnswer + `"}]}]` + usage + `}`
}

// A non-stream answer the upstream reports no usage for is booked on an
// estimate and says so — chat, and Responses relayed or translated — as the
// gateway's handlers book it. It used to be booked at nothing. A usage frame
// of zeros counts as none: the gateway's /v1/responses estimates a turn whose
// two counts are both zero, and its /v1/chat/completions each count on its own.
// An answer the upstream did report is booked on its numbers, unmarked.
func TestPlayground_NonStreamAnswer_NoUsage_IsEstimated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const chatBody = `{"model":"test-model","messages":[{"role":"user","content":"` + pgLedgerPrompt + `"}]}`
	const responsesBody = `{"model":"test-model","input":"` + pgLedgerPrompt + `"}`
	const relayedBody = `{"model":"native-model","input":"` + pgLedgerPrompt + `"}`
	const zeroUsage = `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`
	const reportedUsage = `,"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}`
	wantIn, wantOut := token.Estimate(pgLedgerPrompt), token.Estimate(pgNoUsageAnswer)
	for _, tc := range []struct {
		name      string
		estimated bool
		wantIn    int
		wantOut   int
		// answer runs the request and returns the usage database and the answer.
		answer func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder)
	}{
		{"chat, no usage", true, wantIn, wantOut, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgNoUsageProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/chat", h.Chat, chatBody)
		}},
		{"chat, a usage frame of zeros", true, wantIn, wantOut, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgZeroUsageProvider{pgNoUsageProvider{pgStreamProvider{name: "fake"}}})
			return db, pgPost(t, "/admin/api/playground/chat", h.Chat, chatBody)
		}},
		{"chat, usage reported", false, 1000, 50, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgBenignProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/chat", h.Chat, chatBody)
		}},
		{"responses, translated, no usage", true, wantIn, wantOut, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgNoUsageProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, responsesBody)
		}},
		{"responses, translated, a usage frame of zeros", true, wantIn, wantOut, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgZeroUsageProvider{pgNoUsageProvider{pgStreamProvider{name: "fake"}}})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, responsesBody)
		}},
		{"responses, translated, usage reported", false, 1000, 50, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgBenignProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, responsesBody)
		}},
		{"responses, relayed, no usage", true, wantIn, wantOut, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", body: pgRelayedAnswer("")})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, relayedBody)
		}},
		{"responses, relayed, a usage object of zeros", true, wantIn, wantOut, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", body: pgRelayedAnswer(zeroUsage)})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, relayedBody)
		}},
		{"responses, relayed, usage reported", false, 12, 4, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", body: pgRelayedAnswer(reportedUsage)})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, relayedBody)
		}},
		// One count at zero is the upstream's number, not a missing one: only a
		// turn whose two counts are both zero is estimated.
		{"responses, relayed, only the input reported", false, 100, 0, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", body: pgRelayedAnswer(`,"usage":{"input_tokens":100,"output_tokens":0,"total_tokens":100}`)})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, relayedBody)
		}},
		{"responses, relayed, only the output reported", false, 0, 60, func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgNativeStreamHandler(t, db, gs, &pgRespNativeProvider{name: "native", body: pgRelayedAnswer(`,"usage":{"input_tokens":0,"output_tokens":60,"total_tokens":60}`)})
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, relayedBody)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, w := tc.answer(t)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			assert.Equal(t, tc.estimated, row.TokensEstimated, "an estimated turn says so; a reported one is not marked")
			assert.Equal(t, tc.wantIn, row.InputTokens, "input tokens")
			assert.Equal(t, tc.wantOut, row.OutputTokens, "output tokens")
			wantCost := (float64(tc.wantIn)*0.01 + float64(tc.wantOut)*0.03) / 1000
			assert.InDelta(t, wantCost, row.Cost, 1e-12, "priced like any other turn")
			assert.Equal(t, "", row.StreamEnd, "a non-stream row has no stream end")
		})
	}
}

// A playground chat route with the two budget middlewares, for a guardrail
// whose checks fail — with or without GuardrailsRequest in front, as the
// caller chooses.
func pgBudgetChatRouter(t *testing.T, gs *guardrail.GuardrailService, h *PlaygroundHandler, guarded bool) (*gin.Engine, *service.BudgetService) {
	t.Helper()
	mr := miniredis.RunT(t)
	budgetSvc := service.NewBudgetService(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	team := &model.Team{ID: 42, BudgetLimit: 100, BudgetPeriod: "monthly"}
	org := &model.Organization{ID: 7, BudgetLimit: 500, BudgetPeriod: "monthly"}
	teamCache := middleware.NewTeamCache(pgBudgetTeamRepo{team}, t.Context())
	orgCache := middleware.NewOrgCache(pgBudgetOrgRepo{org}, t.Context())

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("team_id", int64(42))
		c.Set("org_id", int64(7))
		c.Next()
	})
	r.Use(middleware.AdminBudgetCheck(budgetSvc, teamCache, orgCache))
	r.Use(middleware.AdminReportBudgetUsage(budgetSvc, pgNoAlerts{}, teamCache, orgCache))
	if guarded {
		r.Use(middleware.GuardrailsRequest(gs, nil))
	}
	r.POST("/admin/api/playground/chat", h.Chat)
	return r, budgetSvc
}

// The response-direction check of a non-stream chat answer can fail (the
// guardrail itself is down, or its check ran out of time). Under a fail-closed
// policy the answer is not delivered: the console gets the gateway's refusal,
// and the turn is booked like a refused one. Under fail-open it is delivered.
// This used to deliver the answer either way.
func TestPlayground_ChatNonStream_WhenTheResponseCheckFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const cost = 0.0115
	for _, tc := range []struct {
		name     string
		failOpen bool
		status   int
	}{
		{"fail-closed: refused, and booked", false, http.StatusServiceUnavailable},
		{"fail-open: delivered", true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A usage database on one connection (the row is read back from another
			// goroutine's write); the failing guardrail service brings its own.
			gs := pgFailingGuardrailSvc(t, tc.failOpen)
			db, _ := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgBenignProvider{pgStreamProvider{name: "fake"}})
			r, budgetSvc := pgBudgetChatRouter(t, gs, h, false)
			before, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/api/playground/chat",
				strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)))
			require.Equal(t, tc.status, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			assert.Equal(t, tc.status, row.StatusCode)
			assert.InDelta(t, cost, row.Cost, 1e-12, "generated and billed all the same")
			after, _, _ := budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)
			assert.InDelta(t, cost, after-before, 1e-9, "the organization budget is charged what the row says")
			if tc.failOpen {
				assert.Empty(t, row.ErrorType, "a delivered answer carries no refusal")
				assert.Contains(t, w.Body.String(), "all good", "the answer went out")
			} else {
				kind, message := pgAnsweredError(t, w.Body.String())
				assert.Equal(t, "guardrail_error", kind)
				assert.Equal(t, "guardrail service unavailable", message)
				assertRefusalRow(t, row, http.StatusServiceUnavailable, "service_unavailable", message, "guardrail_unavailable")
			}
		})
	}
}
