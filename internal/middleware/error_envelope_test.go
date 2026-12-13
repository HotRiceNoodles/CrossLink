package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// decodedGatewayError reads both error envelopes: the Anthropic one carries a
// top-level "type", the OpenAI one carries a "code" inside "error".
type decodedGatewayError struct {
	TopLevelType string `json:"type"`
	Error        struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

func TestAuthErrorEnvelope_MatchesRouteProtocol(t *testing.T) {
	t.Parallel()
	r := setupRouter()
	r.Use(Auth("secret", nil, nil, service.NoopPolicy{}, nil, nil))
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	// One gin tree per method: POST covers the chat/messages/batch surfaces.
	for _, p := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses", "/v1/batches"} {
		r.POST(p, ok)
	}

	do := func(path string) decodedGatewayError {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equal(t, http.StatusUnauthorized, w.Code, path)
		var e decodedGatewayError
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &e), path)
		return e
	}

	anthropic := do("/v1/messages")
	assert.Equal(t, "error", anthropic.TopLevelType, "/v1/messages keeps the Anthropic envelope")
	assert.Equal(t, "authentication_error", anthropic.Error.Type)
	assert.Empty(t, anthropic.Error.Code)

	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/batches"} {
		openai := do(path)
		assert.Empty(t, openai.TopLevelType, "%s: no Anthropic top-level type", path)
		assert.Equal(t, "authentication_error", openai.Error.Type, path)
		assert.Equal(t, "authentication_error", openai.Error.Code, path)
		assert.Contains(t, openai.Error.Message, "Authorization: Bearer", "%s: names both accepted headers", path)
	}
}

func TestRequireRouteErrorEnvelope_MatchesRouteProtocol(t *testing.T) {
	t.Parallel()
	// The key is limited to the Anthropic route, so the OpenAI route is denied.
	key := &model.APIKey{AllowedRoutes: datatypes.JSON(`["anthropic"]`)}
	r := setupRouter()
	r.Use(func(c *gin.Context) { c.Set("api_key", key); c.Next() })
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.POST("/v1/messages", RequireRoute("anthropic"), ok)
	r.POST("/v1/chat/completions", RequireRoute("openai"), ok)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	var e decodedGatewayError
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &e))
	assert.Empty(t, e.TopLevelType, "the OpenAI route answers in the OpenAI envelope")
	assert.Equal(t, "route not allowed for this key", e.Error.Message)
	assert.Equal(t, "permission_error", e.Error.Code)
}

func TestLogRouteTypeFromPath_BatchRoutes(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"/v1/batch", "/v1/batches", "/v1/batch/:id",
		"/v1/batches/:id", "/v1/batches/:id/cancel",
	} {
		assert.Equal(t, "batch", logRouteTypeFromPath(p), p)
	}
}

// Every route family a shared middleware can refuse, with the envelope its
// clients parse. Extra fields ride inside the gateway envelopes only.
func TestWriteError_EnvelopePerRouteFamily(t *testing.T) {
	t.Parallel()
	r := setupRouter()
	echo := func(c *gin.Context) {
		WriteErrorWith(c, http.StatusServiceUnavailable, "billing_integrity_blocked", "ledger degraded", gin.H{"reason": "wal", "since": "t0"})
	}
	for _, tc := range []struct{ path, want string }{
		{"/v1/chat/completions", `{"error":{"code":"billing_integrity_blocked","message":"ledger degraded","reason":"wal","since":"t0","type":"billing_integrity_blocked"}}`},
		{"/portal/api/usage", `{"error":{"code":"billing_integrity_blocked","message":"ledger degraded","reason":"wal","since":"t0","type":"billing_integrity_blocked"}}`},
		{"/mcp", `{"error":{"code":"billing_integrity_blocked","message":"ledger degraded","reason":"wal","since":"t0","type":"billing_integrity_blocked"}}`},
		{"/v1/messages", `{"type":"error","error":{"type":"billing_integrity_blocked","message":"ledger degraded","reason":"wal","since":"t0"}}`},
		{"/admin/api/keys", `{"error":"ledger degraded","error_code":"billing_integrity_blocked"}`},
	} {
		r.GET(tc.path, echo)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, tc.path)
		assert.JSONEq(t, tc.want, w.Body.String(), tc.path)
	}
}

// With no route matched there is no template to classify by; the raw path decides.
func TestWriteError_UnmatchedRouteFallsBackToURLPath(t *testing.T) {
	t.Parallel()
	r := setupRouter()
	r.NoRoute(func(c *gin.Context) {
		WriteError(c, http.StatusUnauthorized, "authentication_error", "missing API key")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.JSONEq(t, `{"error":{"code":"authentication_error","message":"missing API key","type":"authentication_error"}}`, w.Body.String())

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.JSONEq(t, `{"type":"error","error":{"type":"authentication_error","message":"missing API key"}}`, w.Body.String())
}

// exhaustedBudgetStub rejects every scope it is asked about.
type exhaustedBudgetStub struct {
	service.BudgetServiceInterface // unused here
}

func (exhaustedBudgetStub) CheckBudget(_ context.Context, _, _, _ string, limit float64) (float64, float64, bool) {
	return limit, limit, true
}

// The budget middleware runs before every chat route: one verdict, two envelopes.
func TestBudgetCheck_RefusalMatchesRouteProtocol(t *testing.T) {
	t.Parallel()
	r := setupRouter()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{ID: 1, MaxBudget: 5, BudgetPeriod: "monthly"})
		c.Next()
	})
	r.Use(BudgetCheck(exhaustedBudgetStub{}, nil, nil, nil))
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.POST("/v1/chat/completions", ok)
	r.POST("/v1/messages", ok)

	for path, want := range map[string]string{
		"/v1/chat/completions": `{"error":{"code":"budget_exceeded","message":"API key budget exceeded: 5.0000/5.0000","type":"budget_exceeded"}}`,
		"/v1/messages":         `{"type":"error","error":{"type":"budget_exceeded","message":"API key budget exceeded: 5.0000/5.0000"}}`,
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		assert.Equal(t, http.StatusTooManyRequests, w.Code, path)
		assert.JSONEq(t, want, w.Body.String(), path)
	}
}

// The playground shares the budget check but sits outside /v1: its pages read
// the admin envelope, where a nested vendor object rendered as "[object Object]".
func TestAdminBudgetCheck_RefusalUsesAdminEnvelope(t *testing.T) {
	t.Parallel()
	tc, oc, _ := newFailSafeCaches(t) // team 701: limit 100
	r := adminBudgetChain(exhaustedBudgetStub{}, tc, oc, 701, 0)
	r.POST("/admin/api/playground/chat", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/api/playground/chat", nil))
	require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
	assert.JSONEq(t, `{"error":"Team budget exceeded: 100.0000/100.0000","error_code":"budget_exceeded"}`, w.Body.String())
}
