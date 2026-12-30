package handler

// A refusal on /v1/chat/completions leaves one usage row. Found by measuring every lane in a
// real process (2026-12-30): the handler's refusal row and the usage middleware's "failed
// request" row were both written for the same request.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A non-stream answer the guardrail refuses is booked once. /v1/chat/completions wrote two rows:
// the handler's refusal — with the tokens and the cost — and, because the handler did not say it
// had logged, the usage middleware's own row for the unanswered 400, with neither. In a count of
// requests by status the refusal appeared twice. /v1/messages and /v1/responses write one.
func TestChat_NonStreamRefusedByTheGuardrail_WritesOneUsageRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	usageSvc := service.NewUsageService(repository.NewUsageLogRepo(db))
	reg := provider.NewRegistry()
	reg.Register("fake", &fakeNonStreamProvider{name: "fake", resp: secretReply(&domain.OpenAIUsage{PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42})})
	resolver := router.NewResolver(reg, &retestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, nil, nil, nil)
	h.guardrailSvc = gs

	// The chain as the client meets it: the usage-log wrapper around the handler.
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 42}); c.Next() })
	r.Use(middleware.UsageLog(usageSvc))
	r.POST("/v1/chat/completions", h.HandleChatCompletions)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.LimitReader(
		strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`), 1<<20)))
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())

	countRows := func() (int64, error) {
		var n int64
		err := db.Model(&model.UsageLog{}).Count(&n).Error
		return n, err
	}
	require.Eventually(t, func() bool {
		n, err := countRows()
		return err == nil && n >= 1
	}, 3*time.Second, 10*time.Millisecond, "the refusal is booked")
	// The wrapper writes its own row from a goroutine of its own: give it the chance.
	time.Sleep(150 * time.Millisecond)
	var rows []model.UsageLog
	require.NoError(t, db.Order("id").Find(&rows).Error)
	require.Len(t, rows, 1, "one row per request: the refusal's, with what the upstream generated")
	assert.Equal(t, http.StatusBadRequest, rows[0].StatusCode)
	assert.Equal(t, 30, rows[0].InputTokens)
	assert.Equal(t, 12, rows[0].OutputTokens)
}
