package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// emptyModelRepo is a ProviderModelRepo that resolves no models, so
// Resolver.Resolve returns an error and HandleResponses takes its no-route
// early-return path — exercising the C6-closure defer without any upstream call.
type emptyModelRepo struct{}

func (emptyModelRepo) FindByModelName(context.Context, string, int64) ([]model.ProviderModel, error) {
	return nil, nil
}

// TestHandleResponses_NoRoute_PublishesTokensForTPMReconcile is a regression test
// for the commercial C6-closure fix (ec5ca35): /v1/responses is TPM-metered
// (not in the non-token exemption list), so TPMLimit reserves tokens before
// HandleResponses runs. Early returns (here: no route) used to skip
// c.Set("input_tokens"/"output_tokens"), leaving the reservation permanently
// consumed — under upstream outage + client retries this drains TPM quota.
//
// The fix is a defer in HandleResponses that publishes an input estimate on
// early return so ReportTokens reconciles instead of bailing on total=0. This
// test drives one such early-return path and asserts the defer ran. On the
// pre-fix code (no defer) the assertion fails.
func TestHandleResponses_NoRoute_PublishesTokensForTPMReconcile(t *testing.T) {
	resolver := router.NewResolver(provider.NewRegistry(), emptyModelRepo{}, nil, nil, nil, nil, nil, nil)
	h := NewResponsesHandler(resolver, nil, nil, nil, nil, nil, nil)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"x","input":"hello world","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.HandleResponses(c)

	it, ok := c.Get("input_tokens")
	if !ok {
		t.Fatal("input_tokens not published on no-route early return; TPM reservation would leak")
	}
	if v, _ := it.(int); v <= 0 {
		t.Fatalf("input_tokens = %v, want > 0 (defer's estimation fallback should run)", it)
	}
	if _, ok := c.Get("output_tokens"); !ok {
		t.Fatal("output_tokens not published on no-route early return")
	}
}
