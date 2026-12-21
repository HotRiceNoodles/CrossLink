package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Upstream rejections reach the client as the upstream wrote them (gateway
// adaptation plan §5), in the form agent clients recover on.

func TestNormalizeUpstreamRejection(t *testing.T) {
	t.Parallel()
	rejection := func(status int, code, msg string) *provider.ProviderError {
		return &provider.ProviderError{StatusCode: status, Code: code, Message: "provider bad request: " + msg, UpstreamMessage: msg}
	}
	carried := &domain.ProtocolExtensions{
		SourceProtocol: "anthropic",
		RawParams:      map[string]json.RawMessage{"context_management": json.RawMessage(`{"edits":[]}`)},
		Headers:        map[string]string{"anthropic-beta": "context-management-2025-06-27,compact-2026-01-12"},
	}
	cases := []struct {
		name    string
		pe      *provider.ProviderError
		ext     *domain.ProtocolExtensions
		wantHas []string
		wantNot []string
	}{
		{
			name: "openai context length code",
			pe:   rejection(400, "context_length_exceeded", "This model's maximum context length is 128000 tokens."),
			wantHas: []string{
				"prompt is too long (capability_rejected: prompt_too_long)",
				"maximum context length",
			},
		},
		{
			name:    "vendor wording",
			pe:      rejection(400, "", "输入长度超出模型上下文上限"),
			wantHas: []string{"capability_rejected: prompt_too_long"},
		},
		{
			name:    "anthropic own wording",
			pe:      rejection(400, "", "prompt is too long: 213456 tokens > 200000 maximum"),
			wantHas: []string{"capability_rejected: prompt_too_long"},
		},
		{
			name: "third-party rejection of context_management in its own words",
			pe:   rejection(400, "", "Unrecognized request argument: context_management"),
			ext:  carried,
			wantHas: []string{
				"context_management: Extra inputs are not permitted",
				"Upstream response: Unrecognized request argument: context_management",
			},
		},
		{
			name:    "beta value named in the rejection",
			pe:      rejection(400, "", "Invalid beta: compact-2026-01-12"),
			ext:     carried,
			wantHas: []string{"capability_rejected: beta_header:compact-2026-01-12"},
		},
		{
			name:    "422 passes through untouched",
			pe:      rejection(422, "", "some other 422"),
			ext:     carried,
			wantHas: []string{"some other 422"},
			wantNot: []string{"capability_rejected"},
		},
		{
			name:    "context_management named but not sent by this request",
			pe:      rejection(400, "", "context_management is misconfigured upstream"),
			wantNot: []string{"Extra inputs are not permitted"},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := normalizeUpstreamRejection(tc.pe, tc.pe.UpstreamMessage, tc.ext)
			for _, want := range tc.wantHas {
				assert.Contains(t, got, want)
			}
			for _, want := range tc.wantNot {
				assert.NotContains(t, got, want)
			}
		})
	}
}

func TestUpstreamRejectionMessageStatusAndType(t *testing.T) {
	t.Parallel()
	pe := &provider.ProviderError{StatusCode: 400, Message: "provider bad request: nope", UpstreamMessage: "nope"}
	assert.Equal(t, "nope", safeProviderError(pe), "an upstream 400 is returned without the gateway label")
	assert.Equal(t, http.StatusBadRequest, mapProviderErrorStatus(pe))
	assert.Equal(t, http.StatusUnprocessableEntity, mapProviderErrorStatus(&provider.ProviderError{StatusCode: 422}))
	assert.Equal(t, http.StatusUnprocessableEntity, gatewayErrorStatus(&provider.ProviderError{StatusCode: 422}))
	// Any other verdict on the request itself keeps its status and wording
	// too — a 413 used to be answered 502 on chat and 500 on messages.
	tooLarge := provider.ErrorFromResponse(http.StatusRequestEntityTooLarge, []byte(`{"error":{"message":"request body too large"}}`), nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, mapProviderErrorStatus(tooLarge))
	assert.Equal(t, http.StatusRequestEntityTooLarge, gatewayErrorStatus(tooLarge))
	assert.Equal(t, "request body too large", safeProviderError(tooLarge))
	assert.Equal(t, "invalid_request_error", anthropicErrorType(tooLarge))
	// Other statuses keep the historical wording and mapping.
	other := &provider.ProviderError{StatusCode: 500, Message: "provider error (500): boom", UpstreamMessage: "boom"}
	assert.Equal(t, "provider error (500): boom", safeProviderError(other))
	assert.Equal(t, http.StatusBadGateway, mapProviderErrorStatus(other))

	assert.Equal(t, "invalid_request_error", anthropicErrorType(pe))
	assert.Equal(t, "not_found_error", anthropicErrorType(&provider.ProviderError{StatusCode: 400, Type: "not_found_error"}))
	// A too-long rejection is a request error even when the upstream typed it otherwise.
	assert.Equal(t, "invalid_request_error", anthropicErrorType(&provider.ProviderError{StatusCode: 400, Type: "tokens", UpstreamMessage: "context window exceeded"}))
}

func TestShouldRetryHeaderPassedThrough(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	no := false
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	passThroughShouldRetry(c, &provider.ProviderError{ShouldRetry: &no})
	assert.Equal(t, "false", w.Header().Get("x-should-retry"))

	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	passThroughShouldRetry(c2, &provider.ProviderError{})
	assert.Empty(t, w2.Header().Get("x-should-retry"), "an absent upstream header is not invented")
}

// rejectingProvider fails every call with a fixed upstream error.
type rejectingProvider struct{ err error }

func (p *rejectingProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, p.err
}
func (p *rejectingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, p.err
}
func (p *rejectingProvider) Name() string { return "rejecting" }

// The endpoint rejects context_management in its own (non-Anthropic) wording.
const upstreamWording = "Unrecognized field: context_management"

func upstreamRejection(status int) error {
	return &provider.ProviderError{
		StatusCode:      status,
		ErrorType:       provider.ErrorBadRequest,
		Message:         "provider bad request: " + upstreamWording,
		UpstreamMessage: upstreamWording,
	}
}

// A Claude Code style request: context_management is an unmodeled field.
const claudeCodeStyleBody = `{"model":"glm-5","max_tokens":32,"stream":STREAM,"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]},"messages":[{"role":"user","content":"hi"}]}`

func TestAnthropicRoute_UpstreamRejectionPassedThrough(t *testing.T) {
	p := &rejectingProvider{err: upstreamRejection(400)}
	hs := newPlanHarnessWith(t, p, p)
	w := hs.messages(t, nil, strings.Replace(claudeCodeStyleBody, "STREAM", "false", 1), false, 0)

	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "invalid_request_error", body.Error.Type)
	assert.Equal(t, "context_management: Extra inputs are not permitted. Upstream response: "+upstreamWording, body.Error.Message)
	assert.NotContains(t, body.Error.Message, "provider bad request", "the gateway label must not wrap the upstream wording")
}

// A streaming request rejected by the upstream is a real 4xx response, not a
// 200 carrying an SSE error event: agent clients recover on the status, and
// Claude Code streams by default.
func TestAnthropicRoute_UpstreamRejectionOnStreamIsAReal4xx(t *testing.T) {
	p := &rejectingProvider{err: upstreamRejection(422)}
	hs := newPlanHarnessWith(t, p, p)
	w := hs.messages(t, nil, strings.Replace(claudeCodeStyleBody, "STREAM", "true", 1), false, 0)

	require.Equal(t, http.StatusUnprocessableEntity, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
	assert.Contains(t, w.Body.String(), "context_management: Extra inputs are not permitted")
	assert.NotContains(t, w.Body.String(), "event: error")
}
