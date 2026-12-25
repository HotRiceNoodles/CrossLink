package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// probeProvider counts chat calls; modelHits counts requests to the models
// list, which the prober must not make.
type probeProvider struct {
	scriptedProvider
	modelHits int
}

func (p *probeProvider) ListUpstreamModels(ctx context.Context, key string) ([]provider.UpstreamModel, error) {
	return p.ListUpstreamModelsAtPath(ctx, key, "/models")
}

func (p *probeProvider) ListUpstreamModelsAtPath(_ context.Context, _ string, _ string) ([]provider.UpstreamModel, error) {
	p.modelHits++
	return []provider.UpstreamModel{{ID: "m"}}, nil
}

type probeRows struct {
	row *model.Provider
}

func (r probeRows) GetByName(_ context.Context, _ string) (*model.Provider, error) {
	return r.row, nil
}

type probeModels struct {
	first *model.ProviderModel
}

func (m probeModels) FirstByProviderID(_ context.Context, _ int64) (*model.ProviderModel, error) {
	return m.first, nil
}

func newTestProber(health *provider.HealthTracker, prov *probeProvider) *CircuitProber {
	reg := provider.NewRegistry()
	reg.Register(prov.Name(), prov)
	row := &model.Provider{ID: 1, Name: prov.Name(), Status: 1, APIKey: "sk-test"}
	return NewCircuitProber(health, reg, probeRows{row}, probeModels{first: &model.ProviderModel{ProviderModel: "pm-1"}}, nil, time.Second)
}

// A healthy /models list is no recovery signal, whatever it answers: an
// overloaded upstream keeps serving it while every chat request fails — the
// most common outage shape there is. It used to close the account circuit a
// few seconds after chat traffic opened it, erasing the escalation and
// letting every queued request back onto the upstream at once. The list is
// not consulted at all now; a circuit closes only on a served 1-token chat.
func TestCircuitProber_OnlyAServedChatClosesTheCircuit(t *testing.T) {
	t.Parallel()
	for name, chatServes := range map[string]bool{"chat still fails": false, "chat serves again": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			health := provider.NewHealthTrackerWithConfig(1, time.Hour)
			prov := &probeProvider{scriptedProvider: scriptedProvider{name: "minimax"}}
			prov.outcomes = []bool{chatServes}
			health.RecordTransientFailure("minimax", "", 0) // open for an hour
			if health.IsHealthy("minimax") {
				t.Fatal("circuit should be open")
			}

			newTestProber(health, prov).ProbeOnce(context.Background())

			if health.IsHealthy("minimax") != chatServes {
				t.Fatalf("circuit healthy = %v after one probe pass; the models list answered 2xx and the chat probe served = %v", health.IsHealthy("minimax"), chatServes)
			}
			if prov.modelHits != 0 {
				t.Fatalf("the models list must not be consulted for a closing decision, got %d hits", prov.modelHits)
			}
			if prov.callCount() != 1 {
				t.Fatalf("expected exactly one chat probe, got %d", prov.callCount())
			}
		})
	}
}

// A failed probe only logs: the circuit stays open and — critically — the
// prober must never extend openUntil (a failed out-of-band probe must not
// turn the cooldown into an indefinite block).
func TestCircuitProber_FailedProbeLeavesStateUntouched(t *testing.T) {
	t.Parallel()
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	prov := &probeProvider{scriptedProvider: scriptedProvider{name: "minimax"}}
	prov.outcomes = []bool{false, false} // both chat probes fail
	health.RecordTransientFailure("minimax", "", 0)
	var until time.Time
	for _, s := range health.Snapshot() {
		if s.Model == "" {
			until = s.Until
		}
	}

	newTestProber(health, prov).ProbeOnce(context.Background())
	newTestProber(health, prov).ProbeOnce(context.Background())

	if health.IsHealthy("minimax") {
		t.Fatal("failed probes must not close the circuit")
	}
	for _, s := range health.Snapshot() {
		if s.Model == "" && !s.Until.Equal(until) {
			t.Fatalf("openUntil moved after failed probes: %v -> %v", until, s.Until)
		}
	}
	if prov.callCount() != 2 {
		t.Fatalf("expected exactly one chat probe per pass, got %d", prov.callCount())
	}
}

// Transient upstream failure then recovery — the first pass sees the upstream
// still failing and stays open; once real traffic would succeed, the next pass
// closes the circuit (bounded: exactly one chat per pass).
func TestCircuitProber_TransientFailureThenRecovers(t *testing.T) {
	t.Parallel()
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	prov := &probeProvider{scriptedProvider: scriptedProvider{name: "minimax"}}
	prov.outcomes = []bool{false} // first chat probe fails too
	health.RecordTransientFailure("minimax", "", 0)

	p := newTestProber(health, prov)
	p.ProbeOnce(context.Background())
	if health.IsHealthy("minimax") {
		t.Fatal("upstream still failing: circuit must stay open")
	}

	p.ProbeOnce(context.Background()) // chat now succeeds (outcomes exhausted)
	if !health.IsHealthy("minimax") {
		t.Fatal("recovered upstream: circuit must close on the next pass")
	}
}

// Herd bound: one pass probes each open circuit exactly once, however many
// are open (per-circuit-per-interval bound; the half-open single-flight gate
// bounds real traffic on top of this).
func TestCircuitProber_OneProbePerCircuitPerPass(t *testing.T) {
	t.Parallel()
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	names := []string{"pa", "pb", "pc"}
	provs := make([]*probeProvider, len(names))
	reg := provider.NewRegistry()
	for i, n := range names {
		provs[i] = &probeProvider{scriptedProvider: scriptedProvider{name: n}}
		provs[i].outcomes = []bool{true}
		reg.Register(n, provs[i])
		health.RecordTransientFailure(n, "", 0)
	}
	row := &model.Provider{ID: 1, Name: "pa", Status: 1, APIKey: "sk-test"}
	NewCircuitProber(health, reg, probeRows{row}, probeModels{first: &model.ProviderModel{ProviderModel: "pm-1"}}, nil, time.Second).
		ProbeOnce(context.Background())

	for i, n := range names {
		if provs[i].callCount() != 1 {
			t.Fatalf("%s: expected exactly 1 chat probe, got %d", n, provs[i].callCount())
		}
		if !health.IsHealthy(n) {
			t.Fatalf("%s: served chat probe must close the circuit", n)
		}
	}
}

// An adapter without a models list is probed with a 1-token chat on the
// circuit's model like any other, and closes on success.
func TestCircuitProber_ChatProbeClosesCircuit(t *testing.T) {
	t.Parallel()
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	// scriptedProvider has no models methods at all.
	prov := &scriptedProvider{name: "minimax"}
	health.RecordPersistentFailure("minimax", "MiniMax-M3", "model", time.Hour)

	reg := provider.NewRegistry()
	reg.Register("minimax", prov)
	row := &model.Provider{ID: 1, Name: "minimax", Status: 1, APIKey: "sk-test"}
	NewCircuitProber(health, reg, probeRows{row}, probeModels{first: &model.ProviderModel{ProviderModel: "pm-1"}}, nil, time.Second).
		ProbeOnce(context.Background())

	if !health.IsHealthyModel("minimax", "MiniMax-M3") {
		t.Fatal("successful chat probe must close the model-scope circuit")
	}
	if prov.callCount() != 1 {
		t.Fatalf("expected 1 chat probe, got %d", prov.callCount())
	}
}

// Steady state: closed circuits produce no upstream traffic at all.
func TestCircuitProber_NoProbeWhenClosed(t *testing.T) {
	t.Parallel()
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	prov := &probeProvider{scriptedProvider: scriptedProvider{name: "minimax"}}

	newTestProber(health, prov).ProbeOnce(context.Background())

	if prov.callCount() != 0 || prov.modelHits != 0 {
		t.Fatalf("closed circuit must not be probed: chats=%d models=%d", prov.callCount(), prov.modelHits)
	}
}

// When the engine skips a provider because its circuit is open, the skip
// error (FinalError when all routes are skipped) carries the recorded cause.
func TestFallbackEngine_SkipErrorCarriesCause(t *testing.T) {
	health := provider.NewHealthTrackerWithConfig(1, time.Hour)
	health.RecordPersistentFailure("minimax", "test-model", "model", time.Hour)
	health.RecordCause("minimax", "test-model", "not_found", "provider not found: Model not exists")

	engine := NewFallbackEngine(health, router.FallbackConfig{})
	result := engine.ExecuteNonStream(context.Background(), makeRoutes("minimax"),
		func(_ context.Context, _ *router.RouteResult) (any, error) { return "ok", nil })

	if result.FinalError == nil {
		t.Fatal("expected skip error, got nil")
	}
	msg := result.FinalError.Error()
	if !strings.Contains(msg, "circuit breaker open") || !strings.Contains(msg, "not_found") ||
		!strings.Contains(msg, "Model not exists") {
		t.Fatalf("skip error must carry the circuit cause, got %q", msg)
	}
	// The upstream must never be called while the circuit is open.
	if result.Response != nil {
		t.Fatalf("open circuit must not reach upstream, got %v", result.Response)
	}
}

// The fallback engine records the upstream cause on the circuit it opens.
func TestFallbackEngine_RecordsCause(t *testing.T) {
	health := provider.NewHealthTrackerWithConfig(1, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	routes := makeRoutes("minimax")

	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, _ *router.RouteResult) (any, error) {
		return nil, &provider.ProviderError{StatusCode: 404, ErrorType: provider.ErrorNotFound, Message: "provider not found: Model not exists"}
	})
	if result.FinalError == nil {
		t.Fatal("expected failure")
	}

	desc := health.OpenCircuitDescription("minimax", "")
	if desc == "" {
		t.Fatal("expected an open circuit with a description after 3 failures")
	}
	if !strings.Contains(desc, "not_found") || !strings.Contains(desc, "Model not exists") {
		t.Fatalf("description %q missing the recorded cause", desc)
	}
}
