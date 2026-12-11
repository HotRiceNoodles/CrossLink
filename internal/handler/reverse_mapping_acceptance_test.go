package handler

// Reverse-mapping acceptance (2026-11-26, checklist §9.2): the REAL chain —
// admission (envelope-ization) → candidate eligibility (source-protocol
// aware) → the per-candidate param gate → AnthropicProvider against an
// httptest upstream — proving the user-visible outcome: an openai client's
// effort reaches an anthropic upstream as output_config.effort, on the wire,
// whichever spelling the client used (reasoning_effort, or the Responses-style
// reasoning.effort). Since 2026-12-06 a 2026-10-21 upstream takes it by
// version, with no allowed_extensions opt-in on the route.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"gorm.io/datatypes"
)

func TestReverseMapping_Acceptance_OpenAIToAnthropicWire(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		// native chat-completions spelling
		"reasoning_effort": `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`,
		// Responses-style spelling (reasoning.effort), lifted at admission —
		// same wire result as the native param.
		"reasoning_object": `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertEffortReachesAnthropicWire(t, body)
		})
	}
}

func assertEffortReachesAnthropicWire(t *testing.T, body string) {
	t.Helper()

	// 1. Admission: envelope-ization (production runs this in the pre-cache
	// middleware; the handler attaches the envelope to the request).
	env, err := admission.Admit("openai", []byte(body), "")
	if err != nil {
		t.Fatalf("admission: %v", err)
	}
	var req domain.OpenAIRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	req.Extensions = env
	// The handler's step: lift reasoning.effort into the native field.
	admission.LiftReasoningEffort(&req, env)

	// 2. Eligibility: an anthropic upstream takes output_config with no opt-in
	// on the route, whatever its api_version (operator decision 2026-12-10) —
	// a legacy version is not gated.
	legacyRow := &model.Provider{
		AdapterType: "anthropic",
		ExtraConfig: datatypes.JSON(`{"api_version":"2023-06-01"}`),
	}
	routes := []*router.RouteResult{
		{ProviderRow: legacyRow, ProviderModel: "m-legacy"},
	}
	if eligible, skips := service.FilterEffortEligibleRoutes(routes, req.Extensions); len(eligible) != 1 || len(skips) != 0 {
		t.Fatalf("a legacy-version anthropic route must be eligible, eligible=%v skips=%v", eligible, skips)
	}

	// 3. Real adapter against an httptest upstream — capture the wire.
	var gotBody map[string]any
	var gotVersion string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("anthropic-version")
		raw := make([]byte, r.ContentLength)
		n, _ := r.Body.Read(raw)
		_ = json.Unmarshal(raw[:n], &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m1", "type": "message", "role": "assistant", "model": "m",
			"content":     []any{map[string]any{"type": "text", "text": "ok"}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
	}))
	defer up.Close()

	p, err := provider.NewAnthropicProvider("an", up.URL, "k", []byte(`{"api_version":"2026-10-21"}`), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// No AllowedExtensions: the version alone admits the field.
	serving := &router.RouteResult{
		Provider: p,
		ProviderRow: &model.Provider{
			AdapterType: "anthropic",
			ExtraConfig: datatypes.JSON(`{"api_version":"2026-10-21"}`),
		},
		ProviderModel: "m-up",
	}
	eligible, skips := service.FilterEffortEligibleRoutes([]*router.RouteResult{serving}, req.Extensions)
	if len(eligible) != 1 || len(skips) != 0 {
		t.Fatalf("2026-10-21 anthropic route must be eligible without opt-in: %v %v", eligible, skips)
	}
	// The engine closure's step: the per-candidate param gate must not strip it.
	service.ApplyRouteRequestOverrides(&req, serving)
	req.Model = serving.ProviderModel
	if _, err := p.Chat(context.Background(), &req, "k"); err != nil {
		t.Fatal(err)
	}

	// 4. The acceptance assertions.
	if gotVersion != "2026-10-21" {
		t.Fatalf("anthropic-version = %q", gotVersion)
	}
	oc, ok := gotBody["output_config"].(map[string]any)
	if !ok {
		t.Fatalf("upstream body missing output_config: %v", gotBody)
	}
	if oc["effort"] != "high" {
		t.Fatalf("output_config.effort = %v, want high", oc["effort"])
	}
	if _, leaked := gotBody["reasoning_effort"]; leaked {
		t.Fatal("openai-native reasoning_effort must NOT appear on the anthropic wire")
	}
}
