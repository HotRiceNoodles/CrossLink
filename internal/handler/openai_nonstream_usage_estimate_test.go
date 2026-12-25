package handler

import (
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

// runNonStream drives one non-stream chat through handleNonStream and returns
// the context the budget middleware settles from, plus the usage row.
func runNonStream(t *testing.T, resp *domain.OpenAIResponse) (*gin.Context, model.UsageLog) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{Provider: &fakeNonStreamProvider{name: "estimate", resp: resp},
		ProviderModel: "synthetic", ProviderRow: &model.Provider{}, InputPrice: 0.01, OutputPrice: 0.03}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, routes, &domain.OpenAIRequest{Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "weather in Osaka?"}}}, nil, 0, time.Now(), "estimate")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond, "usage row must be written")
	require.Len(t, rows, 1)
	return c, rows[0]
}

// A non-stream answer the upstream returned without usage used to be booked
// 0/0: no tokens on the ledger row, nothing for the budget to settle.
func TestOpenAI_NonStream_NoUsage_BookedFromAnEstimate(t *testing.T) {
	t.Parallel()

	reply := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{
		Role:             "assistant",
		Content:          "The weather in Osaka is 18 degrees and sunny.",
		ReasoningContent: "I should look that up.",
	}}}}
	req := &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "weather in Osaka?"}}}

	c, row := runNonStream(t, reply)

	assert.Equal(t, estimateOpenAIInputTokens(req), c.GetInt("input_tokens"), "the budget settles on the estimate")
	assert.Equal(t, domain.EstimateOutputTokens(reply), c.GetInt("output_tokens"))
	assert.Positive(t, row.InputTokens)
	assert.Positive(t, row.OutputTokens)
	assert.Positive(t, row.Cost, "a response the upstream billed is not free")
}

// Control: an upstream that reports usage is booked exactly as it reported.
func TestOpenAI_NonStream_UsageFromTheUpstreamIsBookedAsReported(t *testing.T) {
	t.Parallel()

	reply := &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "18 degrees and sunny."}}},
		Usage:   domain.OpenAIUsage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
	}

	c, row := runNonStream(t, reply)

	assert.Equal(t, 7, c.GetInt("input_tokens"))
	assert.Equal(t, 3, c.GetInt("output_tokens"))
	assert.Equal(t, 7, row.InputTokens)
	assert.Equal(t, 3, row.OutputTokens)
}
