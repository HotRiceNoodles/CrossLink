package admin

// The usage row of a playground answer the output guardrail refused, on every
// path that writes one, says the answer was refused the way the gateway's rows
// do: a non-stream answer carries the status and the error fields of the
// refusal; a stream was already answering 200, and its row says the guardrail
// ended it (stream_end). The tokens and the cost stay on the row — the
// upstream generated and billed the answer whoever gets to see it.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// pgChatHandler is the playground's chat handler on a provider of the caller's
// choosing, the guardrail service, and pgCacheModelRepo's mapping (0.01 / 0.03).
func pgChatHandler(t *testing.T, db *gorm.DB, gs *guardrail.GuardrailService, p provider.Provider) *PlaygroundHandler {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("fake", p)
	resolver := router.NewResolver(reg, &pgCacheModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)
}

// pgPost drives one playground handler directly, as the console's client would.
func pgPost(t *testing.T, path string, handle gin.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("org_id", int64(7))
	handle(c)
	return w
}

// pgPostGuarded is pgPost behind the console route's GuardrailsRequest — the
// middleware that, in the incremental stream mode, inspects what the handler
// writes and stops a stream that trips a rule.
func pgPostGuarded(t *testing.T, path string, handle gin.HandlerFunc, body string, gs *guardrail.GuardrailService) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("org_id", int64(7))
		c.Next()
	})
	r.Use(middleware.GuardrailsRequest(gs, nil))
	r.POST(path, handle)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// pgAnsweredError is the error envelope a non-stream refusal answered.
func pgAnsweredError(t *testing.T, body string) (kind, message string) {
	t.Helper()
	var v struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &v), body)
	return v.Error.Type, v.Error.Message
}

// assertRefusalRow is the row of a refused non-stream answer: the refusal's
// status and message, the guardrail named as the stage, the rule that decided.
func assertRefusalRow(t *testing.T, row model.UsageLog, status int, errorType, message, rule string) {
	t.Helper()
	assert.Equal(t, status, row.StatusCode, "status code")
	assert.Equal(t, errorType, row.ErrorType, "error type")
	require.NotNil(t, row.ErrorMessage, "error message")
	assert.Equal(t, message, *row.ErrorMessage, "error message")
	require.NotNil(t, row.ErrorStage, "error stage")
	assert.Equal(t, "guardrail", *row.ErrorStage, "error stage")
	assert.True(t, row.GuardrailTriggered, "guardrail triggered")
	assert.Equal(t, rule, row.GuardrailRule, "guardrail rule")
	assert.Empty(t, row.StreamEnd, "a non-stream row has no stream end")
}

// assertStoppedStreamRow is the row of a stream the guardrail stopped: already
// answering 200, so no refusal status — the row says how the stream ended.
func assertStoppedStreamRow(t *testing.T, row model.UsageLog, rule string) {
	t.Helper()
	assert.Equal(t, http.StatusOK, row.StatusCode, "status code")
	assert.Empty(t, row.ErrorType, "error type")
	assert.Nil(t, row.ErrorMessage, "error message")
	assert.Nil(t, row.ErrorStage, "error stage")
	assert.Equal(t, model.StreamEndGuardrailStopped, row.StreamEnd, "stream end")
	assert.True(t, row.GuardrailTriggered, "guardrail triggered")
	assert.Equal(t, rule, row.GuardrailRule, "guardrail rule")
}

// assertDeliveredRow is the row of a delivered answer, as it always was.
func assertDeliveredRow(t *testing.T, row model.UsageLog) {
	t.Helper()
	assert.Equal(t, http.StatusOK, row.StatusCode, "status code")
	assert.Empty(t, row.ErrorType, "error type")
	assert.Nil(t, row.ErrorMessage, "error message")
	assert.Nil(t, row.ErrorStage, "error stage")
}

func TestPlayground_RefusedNonStreamAnswer_SaysSoOnItsRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const chatBody = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name      string
		status    int
		errorType string
		// answer runs the request and returns what the console was answered.
		answer func(t *testing.T) (db *gorm.DB, w *httptest.ResponseRecorder)
	}{
		{"chat, blocked by the guardrail", http.StatusBadRequest, "bad_request", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgBudgetProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/chat", h.Chat, chatBody)
		}},
		{"chat, held for review", http.StatusBadRequest, "bad_request", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			require.NoError(t, db.Exec("UPDATE guardrail_rules SET action='review'").Error)
			h := pgChatHandler(t, db, gs, &pgBudgetProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/chat", h.Chat, chatBody)
		}},
		{"responses, translated, blocked", http.StatusBadRequest, "bad_request", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgRespGuardHandler(t, db, gs)
			return db, pgRespGuardRequest(t, h, false)
		}},
		{"responses, relayed, blocked", http.StatusBadRequest, "bad_request", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			p := &pgRespNativeProvider{name: "native", body: `{"output":[{"type":"function_call","arguments":"{\"value\":\"SE\u0043RET\"}"}]}`}
			h := pgNativeHandler(t, db, gs, p)
			return db, pgNativeRequest(t, h, false, nil)
		}},
		{"responses, translated, a mask that cannot be applied", http.StatusBadRequest, "bad_request", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			require.NoError(t, db.Exec("UPDATE guardrail_rules SET action='mask'").Error)
			h := pgRespGuardHandler(t, db, gs)
			return db, pgRespGuardRequest(t, h, false)
		}},
		{"responses, the guardrail itself failed (fail-closed)", http.StatusServiceUnavailable, "service_unavailable", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			gs := pgFailingGuardrailSvc(t, false)
			db := pgUsageDB(t)
			reg := provider.NewRegistry()
			reg.Register("fake", &pgRespGuardProvider{name: "fake"})
			resolver := router.NewResolver(reg, &pgModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
				router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
			}, nil, nil, nil, nil)
			h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, `{"model":"test-model","input":"hi"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, w := tc.answer(t)
			require.Equal(t, tc.status, w.Code, "body=%s", w.Body.String())
			kind, message := pgAnsweredError(t, w.Body.String())
			require.Contains(t, []string{"guardrail_blocked", "guardrail_error"}, kind, kind)

			row := playgroundRowOf(t, db)
			assertRefusalRow(t, row, tc.status, tc.errorType, message, row.GuardrailRule)
			require.True(t, row.GuardrailTriggered, "a rule is named: %+v", row)
			if tc.status == http.StatusServiceUnavailable {
				// No rule decided: the guardrail itself failed.
				assert.Equal(t, "guardrail_unavailable", row.GuardrailRule)
			} else {
				assert.Equal(t, "pgresp", row.GuardrailRule)
			}
			// The chat cases report usage: generated and billed all the same.
			if strings.HasPrefix(tc.name, "chat") {
				assert.InDelta(t, 0.0115, row.Cost, 1e-12, "1000 in / 50 out at 0.01 / 0.03")
				assert.Equal(t, 1000, row.InputTokens)
				assert.Equal(t, 50, row.OutputTokens)
			}
		})
	}
}

func TestPlayground_RefusedStream_SaysTheGuardrailStoppedIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const chatBody = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
	// A relayed stream whose text trips the keyword rule.
	const nativeSecret = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"the SECRET is out\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":4}}}\n\n"
	for _, tc := range []struct {
		name string
		rule string
		run  func(t *testing.T) (db *gorm.DB, w *httptest.ResponseRecorder)
	}{
		{"chat, window mode, the handler decides", "pgresp", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgBudgetProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/stream", h.StreamChat, chatBody)
		}},
		{"chat, strict mode, the handler decides", "pgresp", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "strict")
			h := pgChatHandler(t, db, gs, &pgBudgetProvider{pgStreamProvider{name: "fake"}})
			return db, pgPost(t, "/admin/api/playground/stream", h.StreamChat, chatBody)
		}},
		{"chat, incremental mode, the output gate stops it", "pgresp", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "incremental")
			h := pgChatHandler(t, db, gs, &pgBudgetProvider{pgStreamProvider{name: "fake"}})
			return db, pgPostGuarded(t, "/admin/api/playground/stream", h.StreamChat, chatBody, gs)
		}},
		{"responses, translated stream, blocked", "pgresp", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "strict")
			h := pgRespGuardHandler(t, db, gs)
			return db, pgRespGuardRequest(t, h, true)
		}},
		{"responses, translated stream, the guardrail itself failed (fail-closed)", "guardrail_unavailable", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			gs := pgFailingGuardrailSvc(t, false)
			db := pgUsageDB(t)
			reg := provider.NewRegistry()
			reg.Register("fake", &pgRespGuardProvider{name: "fake"})
			resolver := router.NewResolver(reg, &pgModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
				router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
			}, nil, nil, nil, nil)
			h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)
			return db, pgPost(t, "/admin/api/playground/responses", h.Responses, `{"model":"test-model","input":"hi","stream":true}`)
		}},
		{"responses, translated stream, the strict buffer overflows", "guardrail_stream_cap", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "strict")
			// A strict buffer far smaller than the turn: the gateway reads the cap from the runtime settings.
			require.NoError(t, db.Exec("INSERT INTO system_settings (key, value) VALUES ('guardrails_stream_strict_max_bytes', '64')").Error)
			gs.RefreshSettings(t.Context())
			h := pgRespGuardHandler(t, db, gs)
			return db, pgRespGuardRequest(t, h, true)
		}},
		{"responses, relayed stream, withheld under strict mode", "pgresp", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "strict")
			h := pgNativeHandler(t, db, gs, &pgRespNativeProvider{name: "native", sse: nativeSecret})
			return db, pgNativeRequest(t, h, true, nil)
		}},
		{"responses, relayed stream, incremental mode, the output gate stops it", "pgresp", func(t *testing.T) (*gorm.DB, *httptest.ResponseRecorder) {
			db, gs := pgRespGuardSetup(t, "incremental")
			h := pgNativeHandler(t, db, gs, &pgRespNativeProvider{name: "native", sse: nativeSecret})
			return db, pgPostGuarded(t, "/admin/api/playground/responses", h.Responses, `{"model":"native-model","input":"hi","stream":true}`, gs)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, w := tc.run(t)
			require.Contains(t, w.Body.String(), "guardrail_", "the guardrail ended the stream: %s", w.Body.String())

			row := playgroundRowOf(t, db)
			assertStoppedStreamRow(t, row, tc.rule)
		})
	}
}

// A delivered answer's row is as it was: 200, no error fields. (The playground
// does not record how a delivered stream ended — that is not this change.)
func TestPlayground_DeliveredAnswer_RowUnchangedByTheRefusalBookkeeping(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const chatBody = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			db, gs := pgRespGuardSetup(t, "window")
			h := pgChatHandler(t, db, gs, &pgBenignProvider{pgStreamProvider{name: "fake"}})
			path, handle := "/admin/api/playground/chat", h.Chat
			if stream {
				path, handle = "/admin/api/playground/stream", h.StreamChat
			}
			w := pgPost(t, path, handle, chatBody)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			row := playgroundRowOf(t, db)
			assertDeliveredRow(t, row)
			assert.False(t, row.GuardrailTriggered)
		})
	}
}

// pgBenignProvider answers with usage and an inoffensive text.
type pgBenignProvider struct{ pgStreamProvider }

func (p *pgBenignProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "all good"}}},
		Usage:   domain.OpenAIUsage{PromptTokens: 1000, CompletionTokens: 50, TotalTokens: 1050},
	}, nil
}

func (p *pgBenignProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: 1000, CompletionTokens: 50}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "all good"}}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}
