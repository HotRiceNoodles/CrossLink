package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// One JSON 403 on one model — the key may use the account and still be denied
// that model — must not take every model of the provider off-line for the
// persistent cooldown. A 403 about the account itself still is.
func TestErrorClassifier_ForbiddenIsTheModelsUnlessTheWordingNamesTheAccount(t *testing.T) {
	t.Parallel()
	forbidden := func(body string) *provider.ProviderError {
		pe := provider.ErrorFromResponse(http.StatusForbidden, []byte(body), nil)
		if pe == nil || provider.ProxyPage(pe) {
			t.Fatalf("fixture must be the API's own JSON 403: %q", body)
		}
		return pe
	}
	c := NewErrorClassifier(stubLoader{}, time.Hour)
	for _, tc := range []struct {
		name, body, scope string
	}{
		{"a model the key may not use", `{"error":{"type":"permission_error","message":"Your API key does not have permission to use the specified resource."}}`, "model"},
		{"a model the organization is not verified for", `{"error":{"message":"Your organization must be verified to use the model gpt-4o.","type":"invalid_request_error","code":"invalid_request_error"}}`, "model"},
		{"a service not offered where the account is", `{"error":{"message":"Country, region, or territory not supported","type":"invalid_request_error","code":"unsupported_country_region_territory"}}`, "account"},
		{"a closed account", `{"error":{"type":"permission_error","message":"Your account has been deactivated."}}`, "account"},
		{"a suspended organization", `{"error":{"message":"Your organization is suspended due to billing issues.","type":"invalid_request_error"}}`, "account"},
		{"a refused credential", `{"error":{"message":"Incorrect API key provided.","type":"invalid_request_error","code":"invalid_api_key"}}`, "account"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := c.Classify("openai_compatible", forbidden(tc.body))
			if !got.Persistent || got.ErrorType != provider.ErrorAuth || got.Scope != tc.scope {
				t.Fatalf("want a persistent auth failure scoped to the %s; got %+v", tc.scope, got)
			}
		})
	}

	// The engine parks exactly the circuit the scope names: the model's, and
	// the provider's other models keep being served.
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	engine.SetClassifier(c)
	denied := forbidden(`{"error":{"type":"permission_error","message":"Your API key does not have permission to use the specified resource."}}`)
	engine.ExecuteNonStream(context.Background(), []*router.RouteResult{makeRouteTyped("a", "openai_compatible")},
		func(context.Context, *router.RouteResult) (any, error) { return nil, denied })
	if health.IsHealthyModel("a", "test-model") {
		t.Fatal("the denied model must be parked")
	}
	if !health.IsHealthyModel("a", "another-model") {
		t.Fatal("the provider's other models must stay in service")
	}
}
