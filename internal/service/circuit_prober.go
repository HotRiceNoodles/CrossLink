package service

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
)

// CircuitProber closes open circuits as soon as the upstream verifiably
// recovers, instead of waiting out the full cooldown. Every interval it scans
// the health snapshot for OPEN circuits and sends one probe per circuit.
// A successful probe calls HealthTracker.ResolveCircuit — the documented C1
// exception for an out-of-band authoritative recovery signal.
//
// Probe semantics: the circuit guards MODEL SERVICEABILITY, and only a served
// request proves it. Every probe is a 1-token real chat on the circuit's
// model (or the provider's first active mapping for an account circuit) — the
// one authoritative "this model serves" evidence. The circuit closes ONLY on
// a 2xx chat. Recovery stampede is bounded three ways: one probe goroutine per
// circuit per interval (>=3s), the half-open single-flight gate in
// HealthTracker for real traffic, and escalating cooldowns for re-tripping
// circuits.
//
// A FAILED probe only logs: it must never call Record*Failure, which would
// push openUntil forward and turn the cooldown into an indefinite block.
type CircuitProber struct {
	health   *provider.HealthTracker
	registry *provider.Registry
	rows     ProberProviderSource
	models   ProberModelSource
	secrets  ProberSecretResolver
	interval time.Duration
}

// ProberProviderSource is the slice of ProviderRepo the prober needs.
type ProberProviderSource interface {
	GetByName(ctx context.Context, name string) (*model.Provider, error)
}

// ProberModelSource is the slice of ProviderModelCRUDRepo the prober needs
// (model name for 1-token chat probes on account-scope circuits).
type ProberModelSource interface {
	FirstByProviderID(ctx context.Context, providerID int64) (*model.ProviderModel, error)
}

// ProberSecretResolver is the slice of SecretResolver the prober needs; nil
// disables reference resolution (plaintext keys pass through).
type ProberSecretResolver interface {
	Resolve(ctx context.Context, ref string) (string, error)
}

func NewCircuitProber(
	health *provider.HealthTracker,
	registry *provider.Registry,
	rows ProberProviderSource,
	models ProberModelSource,
	secrets ProberSecretResolver,
	interval time.Duration,
) *CircuitProber {
	if interval < 3*time.Second {
		interval = 3 * time.Second
	}
	return &CircuitProber{
		health:   health,
		registry: registry,
		rows:     rows,
		models:   models,
		secrets:  secrets,
		interval: interval,
	}
}

// Run probes open circuits every interval until ctx is cancelled.
func (p *CircuitProber) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.probeAll(ctx)
		}
	}
}

// probeConcurrency caps how many circuits ProbeOnce probes SIMULTANEOUSLY.
// Without a global bound, a mass-open event (e.g. an upstream blip opening
// thousands of model circuits) would launch one probe goroutine per circuit
// and stampede the recovering upstream with a burst of /models+chat calls.
const probeConcurrency = 8

// ProbeOnce runs a single probe pass — exported for tests and manual triggers.
func (p *CircuitProber) ProbeOnce(ctx context.Context) { p.probeAll(ctx) }

// probeable reports whether the prober may probe a circuit. Plan-pool account
// circuits ("<provider>#acc:<id>", see provider.AccountHealthKey) and
// quota-window circuits are never probed: a healthy /models list or a 1-token
// chat says nothing about a usage window the upstream is still enforcing, and
// a probe that "succeeded" would put an exhausted account back in rotation.
// They recover through the ordinary half-open path, on real traffic after the
// deadline (docs/design/coding-token-plan-pool.md §8.3).
func probeable(s provider.ProviderHealthSnapshot) bool {
	if s.State != provider.CircuitOpen.String() {
		return false
	}
	return s.Kind != "quota_window" && !strings.Contains(s.Provider, provider.AccountHealthKeySep)
}

func (p *CircuitProber) probeAll(ctx context.Context) {
	open := 0
	for _, s := range p.health.Snapshot() {
		if !probeable(s) {
			continue
		}
		open++
	}
	if open == 0 {
		return // steady state: zero upstream traffic
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeConcurrency)
	for _, s := range p.health.Snapshot() {
		if !probeable(s) {
			continue
		}
		wg.Add(1)
		select {
		case sem <- struct{}{}: // bounded: at most probeConcurrency probes in flight
		case <-ctx.Done(): // cancellation is honored WHILE WAITING for a slot,
			// so a full semaphore under a cancelled/shutting-down pass does
			// not leave goroutines parked indefinitely (review fix).
			wg.Done()
			return
		}
		go func(s provider.ProviderHealthSnapshot) {
			defer wg.Done()
			defer func() { <-sem }()
			p.probeOne(ctx, s)
		}(s)
	}
	wg.Wait()
}

func (p *CircuitProber) probeOne(ctx context.Context, s provider.ProviderHealthSnapshot) {
	// The timeout covers the WHOLE probe chain — provider row lookup, secret
	// resolution, models probe and chat probe. It used to be created AFTER the
	// row query and secret resolution, so a slow repo or secret backend could
	// consume unbounded time (and hold a concurrency slot) before any bound
	// applied (review fix).
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	prov, ok := p.registry.Get(s.Provider)
	if !ok {
		return // provider not registered (removed/renamed) — nothing to probe
	}
	row, err := p.rows.GetByName(pctx, s.Provider)
	if err != nil {
		slog.Warn("circuit prober: provider row not found", "provider", s.Provider, "error", err)
		return
	}
	apiKey := row.APIKey
	if p.secrets != nil {
		resolved, err := p.secrets.Resolve(pctx, apiKey)
		if err != nil {
			slog.Warn("circuit prober: secret resolution failed", "provider", s.Provider, "error", err)
			return
		}
		apiKey = resolved
	}

	modelName := s.Model

	// The authoritative probe is a 1-token real chat on the circuit's model
	// (model-scope circuit) or the provider's first active mapping. A healthy
	// /models list is consulted for nothing: it proves the API host and the
	// credential are up and says nothing about inference. An overloaded
	// upstream keeps answering it while every chat request gets a 5xx — the
	// most common outage shape there is — and the list used to close the
	// account circuit a few seconds after chat traffic opened it, erasing the
	// escalation and letting every queued request back onto the upstream at
	// once (bypassing the half-open gate). A host that is really down fails
	// the chat probe just as cheaply.
	if modelName == "" && p.models != nil {
		if m, err := p.models.FirstByProviderID(pctx, row.ID); err == nil {
			modelName = m.ProviderModel
		}
	}
	if modelName == "" {
		slog.Warn("circuit prober: no model to chat-probe with, circuit stays open",
			"provider", s.Provider, "model", s.Model)
		return // nothing to probe with
	}
	maxTokens := 1
	req := &domain.OpenAIRequest{
		Model:     modelName,
		MaxTokens: &maxTokens,
		Messages:  []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}
	if _, err := prov.Chat(pctx, req, apiKey); err != nil {
		slog.Warn("circuit prober: chat probe failed, circuit stays open",
			"provider", s.Provider, "model", modelName, "error", err)
		return
	}
	p.close(s)
}

func (p *CircuitProber) close(s provider.ProviderHealthSnapshot) {
	p.health.ResolveCircuit(s.Provider, s.Model)
	slog.Info("circuit prober: upstream recovered, circuit closed early",
		"provider", s.Provider, "model", s.Model)
}
