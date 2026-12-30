package admin

// A playground answer the output guardrail refuses was generated — and billed
// by the upstream. Its usage row says so, and the org and team budgets are
// charged the same amount: as they are for a delivered answer, and as the
// gateway's handlers charge a refused one. The row used to be written and the
// budgets never told wherever the handler itself decided the refusal.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pgBudgetProvider reports 1000 input / 50 output tokens and writes a text
// the response guardrail stops — non-stream in the message, stream in a delta
// after its usage frame.
type pgBudgetProvider struct{ pgStreamProvider }

func (p *pgBudgetProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "the SECRET is out"}}},
		Usage:   domain.OpenAIUsage{PromptTokens: 1000, CompletionTokens: 50, TotalTokens: 1050},
	}, nil
}

func (p *pgBudgetProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: 1000, CompletionTokens: 50}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "the SECRET is out"}}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// The team and org the console's playground middlewares read the budgets of.
type pgBudgetTeamRepo struct{ team *model.Team }

func (r pgBudgetTeamRepo) GetByID(context.Context, int64) (*model.Team, error) { return r.team, nil }

type pgBudgetOrgRepo struct{ org *model.Organization }

func (r pgBudgetOrgRepo) GetByID(context.Context, int64) (*model.Organization, error) {
	return r.org, nil
}

type pgNoAlerts struct{}

func (pgNoAlerts) CheckAndAlert(context.Context, string, string, string, float64, float64) {}

// The gateway's own route wires the console's playground routes between
// AdminBudgetCheck and AdminReportBudgetUsage, under GuardrailsRequest, on
// caches of the caller's team and org. Each case gets a fresh database, so the
// budgets start at zero and exactly one usage row is expected.
//
// Where a refusal is decided differs by path and by the configured stream
// mode, and that is what the cases name:
//
//   - a non-stream answer is decided by the handler itself;
//   - in the incremental stream mode the output gate of the route (installed
//     by GuardrailsRequest) stops the stream where it is written and cancels
//     the request; the handler then ends it as a cut stream and books it there
//     — so this one was charged before the fix as well;
//   - in the strict and the window stream modes there is no gate: the
//     handler's own guard decides, and that branch used to skip the booking.
func TestPlayground_GuardrailRefusedAnswerIsChargedToTheBudgets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stream     bool
		streamMode string
		byTheGate  bool // the route's output gate stops the stream, not the handler
	}{
		{"non-stream, the handler decides", false, "incremental", false},
		{"stream, incremental mode, the output gate stops it", true, "incremental", true},
		{"stream, strict mode, the handler decides", true, "strict", false},
		{"stream, window mode, the handler decides", true, "window", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			db, gs := pgRespGuardSetup(t, tc.streamMode)
			mr := miniredis.RunT(t)
			budgetSvc := service.NewBudgetService(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
			const teamID, orgID = 42, 7
			// The mapping is pgCacheModelRepo's: 0.01 in / 0.03 out per 1K.
			const cost = 0.0115 // 1000 × 0.01 + 50 × 0.03, over 1000
			team := &model.Team{ID: teamID, BudgetLimit: 100, BudgetPeriod: "monthly"}
			org := &model.Organization{ID: orgID, BudgetLimit: 500, BudgetPeriod: "monthly"}
			teamCache := middleware.NewTeamCache(pgBudgetTeamRepo{team}, t.Context())
			orgCache := middleware.NewOrgCache(pgBudgetOrgRepo{org}, t.Context())

			reg := provider.NewRegistry()
			reg.Register("fake", &pgBudgetProvider{pgStreamProvider{name: "fake"}})
			resolver := router.NewResolver(reg, &pgCacheModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
				router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
			}, nil, nil, nil, nil)
			h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)

			path, handle := "/admin/api/playground/chat", h.Chat
			if tc.stream {
				path, handle = "/admin/api/playground/stream", h.StreamChat
			}
			r := gin.New()
			r.Use(func(c *gin.Context) {
				// What the JWT middleware leaves: ints the middlewares read with GetInt64.
				c.Set("team_id", int64(teamID))
				c.Set("org_id", int64(orgID))
				c.Next()
			})
			// The console's playground group, in its order.
			r.Use(middleware.AdminBudgetCheck(budgetSvc, teamCache, orgCache))
			r.Use(middleware.AdminReportBudgetUsage(budgetSvc, pgNoAlerts{}, teamCache, orgCache))
			r.Use(middleware.GuardrailsRequest(gs, nil))
			r.POST(path, handle)

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path,
				strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)))
			require.Contains(t, w.Body.String(), "guardrail_blocked", "the guardrail refuses the answer: %s", w.Body.String())
			if tc.byTheGate {
				require.Equal(t, "incremental", w.Header().Get("X-Guardrail-Stream-Mode"), "the gate was installed, not fallen back from: %s", w.Body.String())
			}

			row := playgroundRowOf(t, db)
			require.True(t, row.GuardrailTriggered, "the row says the guardrail refused it")
			assert.InDelta(t, cost, row.Cost, 1e-12, "generated and billed all the same")
			// The budgets are charged before the handler returns, off the
			// request context: what the row says, to the digit.
			spent, _, _ := budgetSvc.CheckBudget(t.Context(), "team", "42", "monthly", team.BudgetLimit)
			assert.InDelta(t, cost, spent, 1e-9, "the team budget is charged what the row says")
			spent, _, _ = budgetSvc.CheckBudget(t.Context(), "org", "7", "monthly", org.BudgetLimit)
			assert.InDelta(t, cost, spent, 1e-9, "the org budget is charged what the row says")
		})
	}
}
