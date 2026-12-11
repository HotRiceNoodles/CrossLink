package service

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"gorm.io/datatypes"
)

// output_config eligibility (2026-11-25 checklist §6.1, revised 2026-12-06
// and 2026-12-10): the candidate filter that runs before the fallback engine
// and before the ceiling reservation. output_config forwards wherever the
// upstream can take it — no per-route opt-in, no api_version gate.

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
		effortRoute("anthropic", "2026-10-21"),                                  // forwarded, whatever the version
		effortRoute("anthropic", "2023-06-01", "output_config"),                 // a legacy version forwards all the same
		effortRoute("openai_compatible", "v1"),                                  // by translation, no opt-in
		effortRoute("openai_compatible", "v1", "output_config"),                 // ditto
		effortRoute("ollama", "v1"),                                             // by translation (same adapter type)
		effortRoute("azure_openai", "v1"),                                       // by translation (shared marshaler)
		effortRoute("mock", "v1", "output_config"),                              // unverified family
		{ProviderModel: "no-row", AllowedExtensions: []string{"output_config"}}, // no provider row
	}
	eligible, skips := FilterEffortEligibleRoutes(routes, anthropicEffortEnvelope())
	if len(eligible) != 6 {
		t.Fatalf("eligible = %d, want 6 (anthropic ×2 + OpenAI-wire translators ×4)", len(eligible))
	}
	wantAdapters := []string{"anthropic", "anthropic", "openai_compatible", "openai_compatible", "ollama", "azure_openai"}
	for i, want := range wantAdapters {
		if got := eligible[i].ProviderRow.AdapterType; got != want {
			t.Fatalf("eligible[%d] = %s, want %s (eligible set: %v)", i, got, want, eligible)
		}
	}
	if len(skips) != 2 {
		t.Fatalf("skips = %d, want 2", len(skips))
	}
	wantReasons := []string{
		"adapter family mock cannot forward output_config",
		"cannot forward output_config",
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
// native param on every OpenAI-wire adapter — azure_openai included — and an
// anthropic upstream takes it whatever its version.
func TestFilterEffortEligibleRoutes_NativeCarry(t *testing.T) {
	t.Parallel()
	env := &domain.ProtocolExtensions{
		SourceProtocol: "openai",
		Params:         map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high"}`)},
	}
	routes := []*router.RouteResult{
		effortRoute("openai_compatible", "v1"),
		effortRoute("azure_openai", "v1"),
		effortRoute("ollama", "v1"),
		effortRoute("anthropic", "2026-10-21"),
		effortRoute("anthropic", "2023-06-01"),
		effortRoute("mock", "v1", "output_config"),
	}
	eligible, skips := FilterEffortEligibleRoutes(routes, env)
	if len(eligible) != 5 {
		t.Fatalf("eligible = %d, want 5 (OpenAI-wire ×3 + anthropic ×2)", len(eligible))
	}
	if len(skips) != 1 || !containsStr(skips[0].Error.Error(), "adapter family mock cannot forward") {
		t.Fatalf("only the unverified family is skipped, got %v", skips)
	}
}

// When no route can put output_config on the wire the request is not refused
// (operator decision 2026-12-10): the chain comes back as configured, so the
// upstream decides what to make of what it receives.
func TestFilterEffortEligibleRoutes_NoCapableRouteKeepsTheChain(t *testing.T) {
	t.Parallel()
	chain := []*router.RouteResult{
		effortRoute("mock", "v1", "output_config"),
		{ProviderModel: "no-row", AllowedExtensions: []string{"output_config"}},
	}
	got, skips := FilterEffortEligibleRoutes(chain, anthropicEffortEnvelope())
	if len(got) != 2 || skips != nil {
		t.Fatalf("chain = %v skips = %v, want the configured chain untouched", got, skips)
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
