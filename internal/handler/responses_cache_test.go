package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/translator"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// KV-cache 命中观测修复(断点 C/D,= 矩阵 G-R4)的回归:/v1/responses
// 四条提取分支(3A 非流/流、3B 非流/流)此前全部丢弃 cache 字段,
// responses 行的 cache_read/cache_creation(及 reasoning)恒为 0。

// fakeResponses3AProvider serves the RAW passthrough path (ResponsesProvider).
type fakeResponses3AProvider struct{ raw []byte }

func (p *fakeResponses3AProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}
func (p *fakeResponses3AProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}
func (p *fakeResponses3AProvider) Name() string { return "resp-3a" }
func (p *fakeResponses3AProvider) Responses(_ context.Context, _ []byte, _ string) (io.ReadCloser, int, error) {
	return io.NopCloser(bytes.NewReader(p.raw)), http.StatusOK, nil
}

var _ provider.ResponsesProvider = (*fakeResponses3AProvider)(nil)

func doResponsesRequest(t *testing.T, h *ResponsesHandler) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.POST("/v1/responses", h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// 断点 C(3A 非流):raw body 的 input_tokens_details.cached_tokens 落库。
func TestResponses3A_CacheFieldsPersisted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	raw := []byte(`{"id":"resp_1","object":"response","usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":640},"output_tokens_details":{"reasoning_tokens":31}}}`)
	h := NewResponsesHandler(
		newImageTestResolverFor(t, `{"supports_responses":true}`, &fakeResponses3AProvider{raw: raw}),
		svc, nil, nil, nil, nil, nil)
	w := doResponsesRequest(t, h)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, 640, rows[0].CacheReadTokens, "断点 C: 3A cached_tokens must reach usage_logs")
	assert.Equal(t, 100, rows[0].InputTokens)
	assert.Equal(t, 31, rows[0].ReasoningTokens)
	// Token-priced rows record the cache price adjustment: 0 under the
	// Responses default (list price), never NULL.
	require.NotNil(t, rows[0].CacheDiscount, "responses rows must record cache_discount")
	assert.Zero(t, *rows[0].CacheDiscount)
}

// 断点 D(3B 非流):翻译器填好的 details + cache_creation 不再被 setter 丢弃。
func TestResponses3B_CacheFieldsPersisted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	p := &responses3BCapturingProvider{}
	p.chatOverride = func() *domain.OpenAIResponse {
		return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
			Usage: domain.OpenAIUsage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120,
				PromptTokensDetails:     &domain.PromptTokensDetails{CachedTokens: 512},
				CacheCreationTokens:     96,
				CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 42}}}
	}
	h := NewResponsesHandler(newImageTestResolverFor(t, ``, p), svc, nil, nil, nil, nil, nil)
	w := doResponsesRequest(t, h)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, 512, rows[0].CacheReadTokens, "断点 D: 3B cached_tokens must reach usage_logs")
	assert.Equal(t, 96, rows[0].CacheCreationTokens, "断点 D: 3B cache_creation must reach usage_logs")
	assert.Equal(t, 42, rows[0].ReasoningTokens)
}

// 断点 C(3A 流式):terminal response.completed 事件的 cache 字段被 peek 取出。
func TestStreamRawWithPeek_ExtractsCacheFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5,"input_tokens_details":{"cached_tokens":77},"output_tokens_details":{"reasoning_tokens":9}}}}` + "\n\n"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"))
	assert.Equal(t, 10, ctxInt(c, "input_tokens"))
	assert.Equal(t, 77, ctxInt(c, "cache_read_tokens"), "断点 C: peek must extract cached_tokens from the terminal event")
	assert.Equal(t, 9, ctxInt(c, "reasoning_tokens"))
}

// 断点 D(翻译半边):ResponsesUsageFromOpenAI 携带 cache_creation。
func TestResponsesUsageFromOpenAI_CarriesCacheCreation(t *testing.T) {
	ru := translator.ResponsesUsageFromOpenAI(domain.OpenAIUsage{
		PromptTokens: 100, CacheCreationTokens: 96,
		PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 512},
	})
	require.NotNil(t, ru.InputTokensDetails)
	assert.Equal(t, 512, ru.InputTokensDetails.CachedTokens)
	assert.Equal(t, 96, ru.CacheCreationTokens, "断点 D: translator must map cache_creation into the internal carrier")
}

// 断点 D(3B 流式收窄):重建的 usage 保留 cache/reasoning 字段(经 helper 入 context)。
func TestSetUsageCacheCtx_FromRebuiltUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	setUsageCacheCtx(c, domain.OpenAIUsage{
		PromptTokensDetails:     &domain.PromptTokensDetails{CachedTokens: 512},
		CacheCreationTokens:     96,
		CompletionTokensDetails: &domain.CompletionTokensDetails{ReasoningTokens: 42},
	})
	assert.Equal(t, 512, ctxInt(c, "cache_read_tokens"))
	assert.Equal(t, 96, ctxInt(c, "cache_creation_tokens"))
	assert.Equal(t, 42, ctxInt(c, "reasoning_tokens"))
}

func ctxInt(c *gin.Context, key string) int {
	v, ok := c.Get(key)
	if !ok {
		return 0
	}
	i, _ := v.(int)
	return i
}
