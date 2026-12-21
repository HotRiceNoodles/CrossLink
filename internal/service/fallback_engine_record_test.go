package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// RecordRefusal and RecordAccepted exist for a dispatch a caller drives
// itself — the /v1/responses raw passthrough connects before an engine loop
// can see the answer. The route must get the verdict the loops would give it.
func TestFallbackEngine_RecordRefusalAndAcceptedMatchTheLoops(t *testing.T) {
	t.Parallel()
	const name, model = "raw", "test-model"
	down := &provider.ProviderError{StatusCode: http.StatusServiceUnavailable, ErrorType: provider.ErrorServer, Message: "provider error (503): down"}

	// How many transient refusals open this tracker's circuit.
	probe := provider.NewHealthTracker()
	threshold := 0
	for probe.IsHealthyModel(name, model) && threshold < 50 {
		threshold++
		NewFallbackEngine(probe, router.FallbackConfig{}).RecordRefusal(context.Background(), makeRoute(name), down)
	}
	if threshold == 0 || threshold >= 50 {
		t.Fatalf("could not find the transient threshold: %d", threshold)
	}

	t.Run("transient refusals open the circuit after the usual number", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		route := makeRoute(name)
		for i := 1; i < threshold; i++ {
			engine.RecordRefusal(context.Background(), route, down)
			if !health.IsHealthyModel(name, model) {
				t.Fatalf("circuit opened after %d refusals, before the threshold %d", i, threshold)
			}
		}
		engine.RecordRefusal(context.Background(), route, down)
		if health.IsHealthyModel(name, model) {
			t.Fatal("circuit still closed at the threshold")
		}
	})

	t.Run("an accepted dispatch starts the count over", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		route := makeRoute(name)
		for i := 1; i < threshold; i++ {
			engine.RecordRefusal(context.Background(), route, down)
		}
		engine.RecordAccepted(context.Background(), route)
		for i := 1; i < threshold; i++ {
			engine.RecordRefusal(context.Background(), route, down)
		}
		if !health.IsHealthyModel(name, model) {
			t.Fatal("refusals from before the accepted dispatch still counted")
		}
	})

	t.Run("a cancelled call says nothing about the route", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		for i := 0; i < threshold*3; i++ {
			engine.RecordRefusal(context.Background(), makeRoute(name), context.Canceled)
			engine.RecordRefusal(context.Background(), makeRoute(name), context.DeadlineExceeded)
		}
		if !health.IsHealthyModel(name, model) {
			t.Fatal("cancellations were counted against the route")
		}
	})
}
