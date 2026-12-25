package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// RecordRefusal and StreamSettled exist for a dispatch a caller drives
// itself — the /v1/responses raw passthrough connects before an engine loop
// can see the answer. The route must get the verdict the loops would give it.
func TestFallbackEngine_RecordRefusalAndSettledMatchTheLoops(t *testing.T) {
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

	t.Run("a settled stream starts the count over", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		route := makeRoute(name)
		for i := 1; i < threshold; i++ {
			engine.RecordRefusal(context.Background(), route, down)
		}
		engine.StreamSettled(context.Background(), route, true)
		for i := 1; i < threshold; i++ {
			engine.RecordRefusal(context.Background(), route, down)
		}
		if !health.IsHealthyModel(name, model) {
			t.Fatal("refusals from before the settled stream still counted")
		}
	})

	t.Run("a cancelled request says nothing about the route", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		for i := 0; i < threshold*3; i++ {
			engine.RecordRefusal(gone, makeRoute(name), context.Canceled)
			engine.RecordRefusal(gone, makeRoute(name), context.DeadlineExceeded)
			engine.StreamSettled(gone, makeRoute(name), false)
		}
		if !health.IsHealthyModel(name, model) {
			t.Fatal("cancellations were counted against the route")
		}
	})

	t.Run("a route that did not answer a live request counts against the route", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		hang := fmt.Errorf("send request: %w", context.DeadlineExceeded)
		if moveOn := engine.RecordRefusal(context.Background(), makeRoute(name), hang); !moveOn {
			t.Fatal("a route that timed out must not end the chain")
		}
		for i := 1; i < threshold; i++ {
			engine.RecordRefusal(context.Background(), makeRoute(name), hang)
		}
		if health.IsHealthyModel(name, model) {
			t.Fatal("timeouts were not counted against the route")
		}

		// A stream that connected and ended without its terminal event is the
		// same failure; one that reached it is a success.
		health = provider.NewHealthTracker()
		engine = NewFallbackEngine(health, router.FallbackConfig{})
		for i := 1; i < threshold; i++ {
			engine.StreamSettled(context.Background(), makeRoute(name), false)
		}
		engine.StreamSettled(context.Background(), makeRoute(name), true)
		if !health.IsHealthyModel(name, model) {
			t.Fatal("a settled stream did not start the count over")
		}
		for i := 0; i < threshold; i++ {
			engine.StreamSettled(context.Background(), makeRoute(name), false)
		}
		if health.IsHealthyModel(name, model) {
			t.Fatal("streams that ended without a terminal event were not counted")
		}
	})

	t.Run("the request's verdict ends the chain and is recorded nowhere", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTracker()
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		rejection := &provider.ProviderError{StatusCode: http.StatusBadRequest, ErrorType: provider.ErrorBadRequest, Message: "invalid value", Type: "invalid_request_error"}
		if provider.RequestRejection(rejection) != true {
			t.Fatal("fixture must be a verdict on the request")
		}
		for i := 0; i < threshold*3; i++ {
			if moveOn := engine.RecordRefusal(context.Background(), makeRoute(name), rejection); moveOn {
				t.Fatal("a verdict on the request must end the chain")
			}
		}
		if !health.IsHealthyModel(name, model) {
			t.Fatal("a verdict on the request was counted against the route")
		}
	})
}
