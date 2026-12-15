package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A mapping's thinking_dialect reaches the /v1/chat/completions closures too:
// they run the same ApplyRouteRequestOverrides as the messages path
// (G-R1 audit), so a GLM-style thinking object from an openai-inbound client
// becomes the switch its upstream reads.
func TestOpenAIChatClosure_AppliesThinkingDialect(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	p := &overrideCapturingProvider{}
	route := &router.RouteResult{
		Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{AdapterType: "openai_compatible"},
		ThinkingDialect: "chat_template_kwargs.thinking",
	}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	req := &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
		Thinking: json.RawMessage(`{"type":"disabled"}`)}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, []*router.RouteResult{route}, req, nil, 0, time.Now(), "")

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, p.got, "provider was not called")
	require.NotNil(t, p.got.Extensions, "the dialect must create the envelope on the candidate copy")
	assert.Equal(t, "chat_template_kwargs.thinking", p.got.Extensions.ThinkingDialect)
	assert.Equal(t, json.RawMessage(`false`), p.got.Extensions.Params["dialect.enable_thinking"])
	assert.Nil(t, req.Extensions, "original request envelope must stay untouched")
}

// The client's reasoning_effort is the unified control: on a route whose
// switch is a chat-template kwarg, a low effort reaches the provider as the
// switch off.
func TestOpenAIChatClosure_ReasoningEffortDrivesTheDialectSwitch(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	p := &overrideCapturingProvider{}
	route := &router.RouteResult{
		Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{AdapterType: "openai_compatible"},
		ThinkingDialect: "chat_template_kwargs.thinking",
	}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	req := &domain.OpenAIRequest{Model: "synthetic", ReasoningEffort: "low", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, []*router.RouteResult{route}, req, nil, 0, time.Now(), "")

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, p.got)
	assert.Equal(t, "chat_template_kwargs.thinking", p.got.Extensions.ThinkingDialect)
	assert.Equal(t, json.RawMessage(`false`), p.got.Extensions.Params["dialect.enable_thinking"])
}
