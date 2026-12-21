package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 矩阵 G-R1/G-R2 回归:responses-3B(翻译路径)必须应用模型级
// request_overrides,且适配器侧的参数剥离必须进入 usage 的 attempts
// 时间线(param_strips)。

type responses3BCapturingProvider struct {
	got         *domain.OpenAIRequest
	recordStrip bool
	// chatOverride, when set, replaces the canned response (cache tests).
	chatOverride func() *domain.OpenAIResponse
}

func (p *responses3BCapturingProvider) Chat(ctx context.Context, req *domain.OpenAIRequest, _ string) (*domain.OpenAIResponse, error) {
	cp := *req
	p.got = &cp
	if p.recordStrip {
		// Simulate the adapter-side strip checkpoint (e.g. anthropic new
		// version sampling dropping temperature).
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{Provider: "resp-cap", Param: "temperature", Reason: "default"})
	}
	if p.chatOverride != nil {
		return p.chatOverride(), nil
	}
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}
func (p *responses3BCapturingProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}
func (p *responses3BCapturingProvider) Name() string { return "resp-cap" }

var _ provider.Provider = (*responses3BCapturingProvider)(nil)

func doResponses3BRequest(t *testing.T, h *ResponsesHandler) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.POST("/v1/responses", h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestResponses3B_AppliesRequestOverrides(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _ := newUsageSvc(t) // logSuccess submits async — a nil svc panics in the goroutine
	p := &responses3BCapturingProvider{}
	h := NewResponsesHandler(
		newImageTestResolverFor(t, `{"request_overrides":{"temperature":0.37}}`, p),
		svc, nil, nil, nil, nil, nil)
	w := doResponses3BRequest(t, h)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, p.got, "3B provider was not called")
	require.NotNil(t, p.got.Temperature)
	assert.InDelta(t, 0.37, *p.got.Temperature, 1e-9, "G-R1: admin override must reach the 3B-translated upstream call")
}

func TestResponses3B_StripAuditReachesUsageAttempts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	p := &responses3BCapturingProvider{recordStrip: true}
	h := NewResponsesHandler(
		newImageTestResolverFor(t, ``, p),
		svc, nil, nil, nil, nil, nil)
	w := doResponses3BRequest(t, h)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	attempts := string(rows[0].Attempts)
	assert.Contains(t, attempts, "temperature", "G-R2: adapter-side strip must appear in the usage attempts timeline")
	assert.Contains(t, attempts, "resp-cap", "strip must be attributed to the attempting provider")
}
