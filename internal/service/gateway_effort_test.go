package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"gorm.io/datatypes"
)

// output_config eligibility (2026-11-25 checklist §6.1, revised 2026-12-06):
// the candidate filter that runs before the fallback engine and before the
// ceiling reservation. output_config forwards wherever the upstream can take
// it — no per-route opt-in.

func effortRoute(adapter, apiVersion string, allowed ...string) *router.RouteResult {
	row := &model.Provider{
		AdapterType: adapter,
		ExtraConfig: datatypes.JSON(`{"api_version":"` + apiVersion + `"}`),
	}
	return &router.RouteResult{
		ProviderRow:       row,
		ProviderModel:     "m-" + adapter,
		AllowedExtensions: allowed,
	}
}

func TestRequestCarriesEffort(t *testing.T) {
	t.Parallel()
	if RequestCarriesEffort(nil) {
		t.Fatal("nil envelope carries nothing")
	}
	env := &domain.ProtocolExtensions{Params: map[string]json.RawMessage{}}
	if RequestCarriesEffort(env) {
		t.Fatal("empty params carries nothing")
	}
	env.Params["anthropic.output_config"] = json.RawMessage(`{"effort":"high"}`)
	if !RequestCarriesEffort(env) {
		t.Fatal("envelope with output_config must carry effort")
	}
}

func anthropicEffortEnvelope() *domain.ProtocolExtensions {
	return &domain.ProtocolExtensions{
		SourceProtocol: "anthropic",
		Params:         map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high"}`)},
	}
}

func TestFilterEffortEligibleRoutes(t *testing.T) {
	t.Parallel()
	routes := []*router.RouteResult{
		effortRoute("anthropic", "2026-10-21"),                                  // by version, no opt-in
		effortRoute("anthropic", "2026-10-21", "output_config"),                 // ditto (an opt-in changes nothing)
		effortRoute("anthropic", "2023-06-01", "output_config"),                 // legacy version: opt-in is no substitute
		effortRoute("openai_compatible", "v1"),                                  // by translation, no opt-in
		effortRoute("openai_compatible", "v1", "output_config"),                 // ditto
		effortRoute("ollama", "v1"),                                             // by translation (same adapter type)
		effortRoute("azure_openai", "v1", "output_config"),                      // marshals the struct only: cannot carry it
		effortRoute("mock", "v1", "output_config"),                              // unverified family
		{ProviderModel: "no-row", AllowedExtensions: []string{"output_config"}}, // no provider row
	}
	eligible, skips := FilterEffortEligibleRoutes(routes, anthropicEffortEnvelope())
	if len(eligible) != 5 {
		t.Fatalf("eligible = %d, want 5 (2026-10-21 anthropic ×2 + openai-wire translators ×3)", len(eligible))
	}
	wantAdapters := []string{"anthropic", "anthropic", "openai_compatible", "openai_compatible", "ollama"}
	for i, want := range wantAdapters {
		if got := eligible[i].ProviderRow.AdapterType; got != want {
			t.Fatalf("eligible[%d] = %s, want %s (eligible set: %v)", i, got, want, eligible)
		}
	}
	if len(skips) != 4 {
		t.Fatalf("skips = %d, want 4", len(skips))
	}
	wantReasons := []string{
		`api_version "2023-06-01" does not accept output_config`,
		"adapter family azure_openai does not forward output_config",
		"adapter family mock does not forward output_config",
		"cannot verify output_config support",
	}
	for i, want := range wantReasons {
		if !skips[i].Skipped {
			t.Fatalf("skip %d must be marked skipped", i)
		}
		if !containsStr(skips[i].Error.Error(), want) {
			t.Fatalf("skip %d reason = %q, want substring %q", i, skips[i].Error.Error(), want)
		}
	}

	// A request without output_config passes through untouched.
	same, noSkips := FilterEffortEligibleRoutes(routes, nil)
	if len(same) != len(routes) || noSkips != nil {
		t.Fatal("a request without output_config must pass through unchanged")
	}
}

// An openai-NATIVE carry (reasoning_effort envelope-ized at admission) is a
// native param on every OpenAI-wire adapter — azure_openai included, where
// the struct field carries it — and still never gates that traffic.
func TestFilterEffortEligibleRoutes_NativeCarry(t *testing.T) {
	t.Parallel()
	env := &domain.ProtocolExtensions{
		SourceProtocol: "openai",
		Params:         map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high"}`)},
	}
	routes := []*router.RouteResult{
		effortRoute("openai_compatible", "v1"),                  // native wire
		effortRoute("azure_openai", "v1"),                       // native wire (struct field)
		effortRoute("ollama", "v1"),                             // native wire
		effortRoute("anthropic", "2026-10-21"),                  // takes it by version
		effortRoute("anthropic", "2023-06-01", "output_config"), // legacy version → gated
		effortRoute("mock", "v1", "output_config"),              // unverified family → gated
	}
	eligible, skips := FilterEffortEligibleRoutes(routes, env)
	if len(eligible) != 4 {
		t.Fatalf("eligible = %d, want 4 (openai-wire ×3 + 2026-10-21 anthropic)", len(eligible))
	}
	if len(skips) != 2 {
		t.Fatalf("skips = %d, want 2", len(skips))
	}
	if !containsStr(skips[0].Error.Error(), "does not accept output_config") {
		t.Fatalf("legacy-version anthropic route must be gated: %v", skips)
	}
}

func TestFilterEffortEligibleRoutes_EmptyIsSentinelTerritory(t *testing.T) {
	t.Parallel()
	// A legacy-version route is incompatible even when opted in.
	legacy := []*router.RouteResult{effortRoute("anthropic", "2023-06-01", "output_config")}
	eligible, _ := FilterEffortEligibleRoutes(legacy, anthropicEffortEnvelope())
	if len(eligible) != 0 {
		t.Fatal("sole incompatible candidate must filter to empty (caller maps to the stable 400)")
	}
	// The sentinel is errors.Is-able through RouteError.
	re := &RouteError{Inner: ErrNoEffortCompatibleRoute, Model: "m"}
	if !errors.Is(re, ErrNoEffortCompatibleRoute) {
		t.Fatal("RouteError must unwrap to the sentinel")
	}
}

func containsStr(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle || indexOf(haystack, needle) >= 0)
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}
