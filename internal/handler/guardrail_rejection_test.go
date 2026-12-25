package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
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

// A response the guardrail refuses was still generated and billed by the
// upstream. It used to leave no trace beyond the usage middleware's fallback
// row — no tokens, no model — and on the chat / messages paths nothing for the
// budget to settle and no TPM reconciliation at all.

func refusedUsageRow(t *testing.T, db *gorm.DB) model.UsageLog {
	t.Helper()
	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond, "the refused response must be booked")
	require.Len(t, rows, 1, "exactly one row: the refusal is booked, not left to the fallback row")
	return rows[0]
}

func assertBookedAsRefused(t *testing.T, row model.UsageLog, status int) {
	t.Helper()
	assert.Equal(t, status, row.StatusCode)
	assert.Equal(t, "bad_request", row.ErrorType, "the bucket the usage middleware gives an unanswered 400")
	require.NotNil(t, row.ErrorStage)
	assert.Equal(t, "guardrail", *row.ErrorStage)
	assert.True(t, row.GuardrailTriggered)
	assert.Equal(t, "synthetic", row.GuardrailRule)
}

func pricedRetestRoutes(p provider.Provider) []*router.RouteResult {
	return []*router.RouteResult{{Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{},
		InputPrice: 0.01, OutputPrice: 0.03}}
}

func secretReply(usage *domain.OpenAIUsage) *domain.OpenAIResponse {
	reply := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
		Message: domain.OpenAIMessage{Role: "assistant", Content: "the SECRET is out there"},
	}}}
	if usage != nil {
		reply.Usage = *usage
	}
	return reply
}

func TestOpenAI_NonStreamGuardrailBlock_BooksTheUpstreamUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	p := &fakeNonStreamProvider{name: "retest", resp: secretReply(&domain.OpenAIUsage{PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42})}
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refused")
	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "guardrail_blocked")

	// What the budget and the TPM counter settle from.
	assert.Equal(t, 30, c.GetInt("input_tokens"))
	assert.Equal(t, 12, c.GetInt("output_tokens"))
	assert.InDelta(t, (30*0.01+12*0.03)/1000, c.GetFloat64("cost"), 1e-12)

	row := refusedUsageRow(t, db)
	assertBookedAsRefused(t, row, http.StatusBadRequest)
	assert.Equal(t, "synthetic", row.ModelRequested, "the row names the model, the fallback row named none")
	assert.Equal(t, 30, row.InputTokens)
	assert.Equal(t, 12, row.OutputTokens)
	assert.InDelta(t, (30*0.01+12*0.03)/1000, row.Cost, 1e-12)
}

// No usage from the upstream: the refusal is booked from an estimate, as a
// delivered response would be.
func TestOpenAI_NonStreamGuardrailBlock_EstimatesWhenTheUpstreamReportsNoUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	p := &fakeNonStreamProvider{name: "retest", resp: secretReply(nil)}
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	req := &domain.OpenAIRequest{Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "what is the weather in Osaka today?"}}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, pricedRetestRoutes(p), req, nil, 0, time.Now(), "refused")
	require.Equal(t, http.StatusBadRequest, w.Code)

	row := refusedUsageRow(t, db)
	assertBookedAsRefused(t, row, http.StatusBadRequest)
	assert.Equal(t, estimateOpenAIInputTokens(req), row.InputTokens)
	assert.Equal(t, domain.EstimateOutputTokens(p.resp), row.OutputTokens)
	assert.Positive(t, row.InputTokens)
	assert.Positive(t, row.OutputTokens)
}

// Fail-closed: a response the guardrail could not check is refused too, and
// was generated just the same.
func TestOpenAI_NonStreamGuardrailFailure_BooksTheResponseItCouldNotCheck(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetFailOpen(false)
	require.NoError(t, db.Exec("DROP TABLE guardrail_rules").Error)
	p := &fakeNonStreamProvider{name: "retest", resp: secretReply(&domain.OpenAIUsage{PromptTokens: 30, CompletionTokens: 12})}
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refused")
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "guardrail_error")

	assert.Equal(t, 30, c.GetInt("input_tokens"), "the TPM reservation is reconciled on the generated tokens")
	assert.Equal(t, 12, c.GetInt("output_tokens"))
	row := refusedUsageRow(t, db)
	assert.Equal(t, http.StatusServiceUnavailable, row.StatusCode)
	assert.Equal(t, "service_unavailable", row.ErrorType)
	require.NotNil(t, row.ErrorStage)
	assert.Equal(t, "guardrail", *row.ErrorStage)
	assert.False(t, row.GuardrailTriggered, "no rule decided: the guardrail itself failed")
	assert.Equal(t, 30, row.InputTokens)
	assert.Equal(t, 12, row.OutputTokens)
}

func TestMessages_NonStreamGuardrailBlock_BooksTheUpstreamUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	h, _ := retestMessagesHandler(t, db, gs, nil,
		&fakeNonStreamProvider{name: "fake", resp: secretReply(&domain.OpenAIUsage{PromptTokens: 30, CompletionTokens: 12})})

	w := retestMessagesPost(t, h, "")
	require.Equal(t, http.StatusBadRequest, w.Code)

	row := refusedUsageRow(t, db)
	assertBookedAsRefused(t, row, http.StatusBadRequest)
	assert.Equal(t, "anthropic", row.RouteType)
	assert.Equal(t, "test-model", row.ModelRequested)
	assert.Equal(t, 30, row.InputTokens)
	assert.Equal(t, 12, row.OutputTokens)
}

func TestResponses_NonStreamGuardrailBlock_BooksTheUpstreamUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _, gs := respRetestHandlerParts(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	p := &respRetestProvider{name: "fake", text: "the SECRET is out there",
		usage: domain.OpenAIUsage{PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42}}
	h := newRespRetestHandler(t, db, gs, nil, p)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", io.LimitReader(
		strings.NewReader(`{"model":"test-model","input":"what is the weather in Osaka today?"}`), 1<<20))
	h.HandleResponses(c)
	require.Equal(t, http.StatusBadRequest, w.Code)

	row := refusedUsageRow(t, db)
	assertBookedAsRefused(t, row, http.StatusBadRequest)
	assert.Equal(t, "responses", row.RouteType)
	assert.Equal(t, "test-model", row.ModelRequested)
	assert.Equal(t, 30, row.InputTokens, "the budget was already charged these; the ledger now says the same")
	assert.Equal(t, 12, row.OutputTokens)
}

// A replay that no longer passes the policy generated nothing: there is
// nothing to book.
func TestResponses_IdemReplayRejectedByPolicy_IsNotBooked(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, mr, gs := respRetestHandlerParts(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	idem := service.NewIdempotencyCache(rdb)
	cached := []byte(`{"output":[{"type":"function_call","arguments":"{\"value\":\"SECRET\"}"}]}`)
	require.NoError(t, idem.Set(t.Context(), 42, "resp-key", &service.CachedResponse{StatusCode: http.StatusOK, Body: cached}))
	h := newRespRetestHandler(t, db, gs, idem, &respRetestProvider{name: "fake", text: "regenerated"})

	w := respRetestPost(t, h, "resp-key")
	require.Equal(t, http.StatusBadRequest, w.Code)

	time.Sleep(50 * time.Millisecond)
	var count int64
	require.NoError(t, db.Model(&model.UsageLog{}).Count(&count).Error)
	assert.Zero(t, count, "a replay rejected before any upstream work books nothing")
}

// Strict mode buffers the whole stream — usage frame included — and discards
// it on a block. The upstream generated all of it.
func TestOpenAIStream_StrictGuardrailBlock_BooksTheUpstreamUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("strict")
	stop := "stop"
	p := &fakeStreamProvider{name: "fake", chunks: []domain.SSEChunk{
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "the SECRET is out there"}}}}},
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{FinishReason: &stop}}}},
		{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: 30, CompletionTokens: 12}}},
		{Done: true},
	}}
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refused")

	assert.Contains(t, w.Body.String(), "guardrail_blocked")
	assert.NotContains(t, w.Body.String(), "SECRET", "strict mode released nothing")
	assert.Equal(t, 30, c.GetInt("input_tokens"))
	assert.Equal(t, 12, c.GetInt("output_tokens"), "the usage frame buffered with the refused content")
	row := refusedUsageRow(t, db)
	assert.Equal(t, 30, row.InputTokens)
	assert.Equal(t, 12, row.OutputTokens)
	assert.True(t, row.GuardrailTriggered)
}

// The same stream without a usage frame: the refusal is booked from an
// estimate of everything the upstream generated, none of which was released.
func TestOpenAIStream_StrictGuardrailBlock_EstimatesUnreleasedOutput(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	gs.SetStreamMode("strict")
	stop := "stop"
	p := &fakeStreamProvider{name: "fake", chunks: []domain.SSEChunk{
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "the SECRET is out there"}}}}},
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{FinishReason: &stop}}}},
		{Done: true},
	}}
	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refused")

	row := refusedUsageRow(t, db)
	assert.Equal(t, token.Estimate("the SECRET is out there"), row.OutputTokens)
	assert.Positive(t, row.OutputTokens, "output used to be booked as zero: nothing had been released")
}
