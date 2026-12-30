package admin

// A Responses stream the route's output gate stops (incremental stream
// inspection) is booked like any refused answer. The gate fails the handler's
// writes and cancels the request where the answer trips the rule — before the
// upstream's usage frame, which is its last message. The translated path used
// to take that for a client that left and write no row; the relayed path wrote
// one with nothing on it. Both now put the turn on the ledger: the usage the
// upstream reported where it did, an estimate where it did not — the way the
// gateway's /v1/responses books a turn it has no usage for.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	"gorm.io/datatypes"
)

// pgFramesProvider streams the frames of the caller's choosing. Where leave is
// set, the first frame goes out at once and the rest only after it is called
// and a moment has passed — the client closed the connection while the
// upstream was still generating, after the first frame was written to it.
type pgFramesProvider struct {
	pgStreamProvider
	frames []domain.SSEChunk
	leave  context.CancelFunc
	// cut closes the stream without its terminal marker: the upstream cut it.
	cut bool
	// hold keeps the stream open after its frames until it is released: the
	// upstream is silent, not done.
	hold <-chan struct{}
}

func (p *pgFramesProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, len(p.frames)+1)
	ch <- p.frames[0]
	rest := p.frames[1:]
	if p.leave != nil {
		go func() {
			time.Sleep(50 * time.Millisecond)
			p.leave()
			for _, f := range rest {
				ch <- f
			}
			if !p.cut {
				ch <- domain.SSEChunk{Done: true}
			}
			if p.hold != nil {
				<-p.hold
			}
			close(ch)
		}()
		return ch, nil
	}
	for _, f := range rest {
		ch <- f
	}
	if !p.cut {
		ch <- domain.SSEChunk{Done: true}
	}
	if p.hold != nil {
		go func() {
			<-p.hold
			close(ch)
		}()
		return ch, nil
	}
	close(ch)
	return ch, nil
}

func pgDelta(text string) domain.SSEChunk {
	return domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: text}}}}}
}

func pgUsageFrame(in, out int) domain.SSEChunk {
	return domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: in, CompletionTokens: out}}}
}

// pgPricedNativeModelRepo is pgNativeModelRepo with token prices: 0.01 / 0.03.
type pgPricedNativeModelRepo struct{}

func (m *pgPricedNativeModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "native-model" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 2, ModelName: name, ProviderModel: "native-fake", Weight: 100, Priority: 1, Status: 1,
		InputPrice: 0.01, OutputPrice: 0.03,
		Provider:    model.Provider{Name: "native", Status: 1},
		ExtraConfig: datatypes.JSON(`{"supports_responses":true}`),
	}}, nil
}

// pgBookedResponsesRouter is the console's Responses route with the middlewares
// that matter to the ledger row: the two budget ones around GuardrailsRequest,
// on caches of the caller's team and org.
func pgBookedResponsesRouter(t *testing.T, gs *guardrail.GuardrailService, h *PlaygroundHandler) (*gin.Engine, *service.BudgetService) {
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
	r.Use(middleware.GuardrailsRequest(gs, nil))
	r.POST("/admin/api/playground/responses", h.Responses)
	return r, budgetSvc
}

func TestPlayground_ResponsesStreamStoppedByOutputGate_BooksTheTurn(t *testing.T) {
	const nativeSecret = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"the SECRET is out\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":4}}}\n\n"
	// What the estimate of the turn is: the request's input as asked, and the
	// answer the upstream produced up to where the gate stopped it.
	const inEstimate = 1 // token.Estimate(`"hi"`)
	outEstimate := token.Estimate("the SECRET is out")
	priced := func(in, out int) float64 { return (float64(in)*0.01 + float64(out)*0.03) / 1000 }

	for _, tc := range []struct {
		name     string
		streamIn int // tokens reported by the upstream before the gate stopped it; 0 = estimated
	}{
		{"the translated stream, its usage frame still to come", 0},
		{"the translated stream, its usage frame arrived first", 1000},
		{"the relayed stream, its terminal event still to come", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, gs := pgRespGuardSetup(t, "incremental")
			var h *PlaygroundHandler
			relayed := strings.HasPrefix(tc.name, "the relayed")
			if relayed {
				reg := provider.NewRegistry()
				reg.Register("native", &pgRespNativeProvider{name: "native", sse: nativeSecret})
				resolver := router.NewResolver(reg, &pgPricedNativeModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
					router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
				}, nil, nil, nil, nil)
				h = NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)
			} else {
				frames := []domain.SSEChunk{pgDelta("the SECRET is out"), pgUsageFrame(1000, 50)}
				if tc.streamIn > 0 {
					frames = []domain.SSEChunk{pgUsageFrame(1000, 50), pgDelta("the SECRET is out")}
				}
				h = pgChatHandler(t, db, gs, &pgFramesProvider{pgStreamProvider: pgStreamProvider{name: "fake"}, frames: frames})
			}
			r, budgetSvc := pgBookedResponsesRouter(t, gs, h)
			modelName := "test-model"
			if relayed {
				modelName = "native-model"
			}

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/api/playground/responses",
				strings.NewReader(`{"model":"`+modelName+`","input":"hi","stream":true}`)))
			require.Contains(t, w.Body.String(), "guardrail_blocked", "the gate stopped the stream: %s", w.Body.String())
			require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())

			row := playgroundRowOf(t, db)
			wantIn, wantOut, estimated := tc.streamIn, 50, false
			if tc.streamIn == 0 {
				wantIn, wantOut, estimated = inEstimate, outEstimate, true
			}
			wantCost := priced(wantIn, wantOut)
			assert.Equal(t, http.StatusOK, row.StatusCode, "the stream was already answering")
			assert.Equal(t, model.StreamEndGuardrailStopped, row.StreamEnd, "the row says the guardrail stopped it")
			assert.True(t, row.GuardrailTriggered)
			assert.Equal(t, "pgresp", row.GuardrailRule)
			assert.Equal(t, wantIn, row.InputTokens, "input tokens")
			assert.Equal(t, wantOut, row.OutputTokens, "output tokens")
			assert.Equal(t, estimated, row.TokensEstimated, "tokens_estimated")
			assert.InDelta(t, wantCost, row.Cost, 1e-12, "the turn is priced like any other")
			// The budgets are charged before the handler returns: what the row says.
			spent, _, _ := budgetSvc.CheckBudget(t.Context(), "team", "42", "monthly", 100)
			assert.InDelta(t, wantCost, spent, 1e-9, "the team budget is charged what the row says")
			spent, _, _ = budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", 500)
			assert.InDelta(t, wantCost, spent, 1e-9, "the org budget is charged what the row says")
		})
	}
}

// pgVanishingClient is a client that goes away as the first frame is written
// to it: the write fails and — as the server does when a client disconnects —
// the request is cancelled.
type pgVanishingClient struct {
	http.ResponseWriter
	gone context.CancelFunc
	once sync.Once
}

func (w *pgVanishingClient) Write([]byte) (int, error) {
	w.once.Do(w.gone)
	return 0, errors.New("write tcp 127.0.0.1:1->127.0.0.1:2: write: broken pipe")
}

func (w *pgVanishingClient) WriteString(string) (int, error) { return w.Write(nil) }

// A client that closes the connection is not the gate — on a path that now
// books a refusal for a stream the gate stops. The second case is the one that
// needs the exact signal: a write to a client that left makes the gate report
// a failure of its own and flag the request, which reads as a verdict. A
// stream the client abandoned writes no refused row.
func TestPlayground_ResponsesStream_ClientLeavingIsNotTakenForTheGate(t *testing.T) {
	const body = `{"model":"test-model","input":"hi","stream":true}`
	for _, tc := range []struct {
		name string
		// logRule: a rule that only logs, so the answer passes the gate while
		// the request is flagged as having tripped a rule.
		logRule bool
		// atWrite: the client goes as a frame is written to it.
		atWrite bool
	}{
		{"the client goes between two frames", true, false},
		{"the client goes as a frame is written", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, gs := pgRespGuardSetup(t, "incremental")
			if tc.logRule {
				require.NoError(t, db.Exec("UPDATE guardrail_rules SET action='log'").Error)
			}
			// The request context, which the server cancels when the client goes.
			reqCtx, cancelReq := context.WithCancel(t.Context())
			t.Cleanup(cancelReq)
			p := &pgFramesProvider{pgStreamProvider: pgStreamProvider{name: "fake"}}
			if tc.atWrite {
				// A clean answer: no verdict is given, the write itself fails.
				p.frames = []domain.SSEChunk{pgDelta("all good"), pgUsageFrame(1000, 50)}
			} else {
				// The rule only logs: the answer passes, and the request is
				// cancelled once the first frame is out.
				p.frames = []domain.SSEChunk{pgDelta("SE"), pgDelta("CRET"), pgUsageFrame(1000, 50)}
				p.leave = cancelReq
			}
			h := pgChatHandler(t, db, gs, p)
			r, _ := pgBookedResponsesRouter(t, gs, h)

			req := httptest.NewRequest(http.MethodPost, "/admin/api/playground/responses", strings.NewReader(body)).WithContext(reqCtx)
			var w http.ResponseWriter = httptest.NewRecorder()
			if tc.atWrite {
				w = &pgVanishingClient{ResponseWriter: httptest.NewRecorder(), gone: cancelReq}
			}
			r.ServeHTTP(w, req)

			// Nothing is written off the request here; give a wrongly booked row time to land.
			time.Sleep(300 * time.Millisecond)
			var refused int64
			require.NoError(t, db.Model(&model.UsageLog{}).Where("stream_end = ?", model.StreamEndGuardrailStopped).Count(&refused).Error)
			assert.Zero(t, refused, "a stream the client abandoned is not a refusal")
		})
	}
}
