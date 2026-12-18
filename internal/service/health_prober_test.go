package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
)

// probePairSource is a fake ListHealthProbePairs: a fixed slice served from a
// programmable offset, so the 200-cap rotation is observable.
type probePairSource struct {
	pairs []repository.HealthProbePair
	calls int
}

func (s *probePairSource) ListHealthProbePairs(_ context.Context, limit, offset int) ([]repository.HealthProbePair, error) {
	s.calls++
	if offset >= len(s.pairs) {
		return nil, nil
	}
	end := offset + limit
	if end > len(s.pairs) {
		end = len(s.pairs)
	}
	return s.pairs[offset:end], nil
}

func probePair(name, model string) repository.HealthProbePair {
	return repository.HealthProbePair{ProviderName: name, Model: model, APIKey: "sk-test"}
}

func newHealthProberTest(t *testing.T, pairs []repository.HealthProbePair, prov provider.Provider) (*HealthProber, *provider.HealthTracker, *MemoryProbeStore, *probePairSource) {
	t.Helper()
	health := provider.NewHealthTrackerWithConfig(3, time.Hour)
	reg := provider.NewRegistry()
	if prov != nil {
		reg.Register(prov.Name(), prov)
	}
	src := &probePairSource{pairs: pairs}
	store := NewMemoryProbeStore()
	p := NewHealthProber(health, reg, src, nil, time.Minute, store)
	return p, health, store, src
}

func runProberPass(t *testing.T, p *HealthProber) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		p.ProbeOnce(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("probe pass did not finish")
	}
}

// A SUCCESS only records the probe result — it must not reset the real
// traffic's failure count, or a channel that failed twice would get its
// slate wiped by a "hi" and need the full threshold again.
func TestHealthProber_SuccessRecordsOkWithoutResettingFailures(t *testing.T) {
	prov := &scriptedProvider{name: "okprov"}
	pairs := []repository.HealthProbePair{probePair("okprov", "glm-5")}
	p, health, store, _ := newHealthProberTest(t, pairs, prov)

	health.RecordTransientFailure("okprov", "glm-5", 0)
	health.RecordTransientFailure("okprov", "glm-5", 0) // threshold 3: still closed

	runProberPass(t, p)

	results, err := store.ListProbes(context.Background())
	if err != nil || len(results) != 1 {
		t.Fatalf("results = %v, err = %v", results, err)
	}
	r := results[0]
	if r.Status != "ok" || r.Provider != "okprov" || r.Model != "glm-5" || r.Error != "" || r.At == 0 {
		t.Fatalf("ok result = %+v", r)
	}
	if prov.callCount() != 1 {
		t.Fatalf("expected exactly one chat probe, got %d", prov.callCount())
	}

	// The probe's success must not have cleared the count: one more real
	// failure reaches the threshold and OPENS.
	health.RecordTransientFailure("okprov", "glm-5", 0)
	if state := health.CircuitState("okprov", "glm-5"); state != provider.CircuitOpen {
		t.Fatalf("circuit state after a third real failure = %v, want open (the probe must not reset the count)", state)
	}
}

// A FAILURE records like a real attempt would: consecutive probe failures
// open the circuit through the ordinary threshold.
func TestHealthProber_FailureRecordsTransient(t *testing.T) {
	prov := &scriptedProvider{name: "badprov"}
	prov.outcomes = []bool{false, false, false}
	pairs := []repository.HealthProbePair{probePair("badprov", "glm-5")}
	p, health, store, _ := newHealthProberTest(t, pairs, prov)

	runProberPass(t, p)
	runProberPass(t, p)
	if state := health.CircuitState("badprov", "glm-5"); state != provider.CircuitClosed {
		t.Fatalf("two transient failures must not open yet, state = %v", state)
	}
	runProberPass(t, p)
	if state := health.CircuitState("badprov", "glm-5"); state != provider.CircuitOpen {
		t.Fatalf("three consecutive probe failures must open, state = %v", state)
	}
	// Latest-per-pair store: three failures on one pair collapse to one entry.
	results, _ := store.ListProbes(context.Background())
	if len(results) != 1 || results[0].Status != "error" || results[0].Error == "" {
		t.Fatalf("error results = %+v", results)
	}
}

// A 429-class failure is a per-model signal: it records on the MODEL key with
// the Retry-After honored, leaving the shared account circuit closed.
func TestHealthProber_RateLimitRecordsModelKey(t *testing.T) {
	base := &scriptedProvider{name: "rlprov"}
	rateLimited := &errOverrideProvider{Provider: base, err: &provider.ProviderError{
		StatusCode: 429, ErrorType: provider.ErrorRateLimit, Message: "rate limited", RetryAfter: 30 * time.Second,
	}}
	pairs := []repository.HealthProbePair{probePair("rlprov", "glm-5")}
	p, health, store, _ := newHealthProberTest(t, pairs, rateLimited)
	// Two real-traffic rate-limit failures already counted on the model key;
	// the probe's own 429 is the third and opens it.
	health.RecordRateLimitFailure("rlprov", "glm-5", 0)
	health.RecordRateLimitFailure("rlprov", "glm-5", 0)

	runProberPass(t, p)

	if state := health.CircuitState("rlprov", "glm-5"); state != provider.CircuitOpen {
		t.Fatalf("model key must open on a 429, state = %v", state)
	}
	if state := health.CircuitState("rlprov", ""); state != provider.CircuitClosed {
		t.Fatalf("a 429 must not open the shared account circuit, state = %v", state)
	}
	results, _ := store.ListProbes(context.Background())
	if len(results) != 1 || results[0].Status != "rate_limited" {
		t.Fatalf("rate-limited results = %+v", results)
	}
	// The cooldown follows the upstream hint (30 s), not the escalation base.
	for _, s := range health.Snapshot() {
		if s.Model == "glm-5" {
			if until := time.Until(s.Until); until <= 0 || until > time.Minute {
				t.Fatalf("cooldown = %v, want ~30s (the upstream's Retry-After)", until)
			}
		}
	}
}

// A 400 is the probe's own fault (a model that refuses a 1-token "hi"), not
// the channel's: it is reported so the admin sees the channel cannot be
// probed, but it never counts toward the circuit.
func TestHealthProber_RefusedProbeDoesNotCount(t *testing.T) {
	base := &scriptedProvider{name: "strictp"}
	refused := &errOverrideProvider{Provider: base, err: &provider.ProviderError{
		StatusCode: 400, ErrorType: provider.ErrorBadRequest, Message: "max_tokens must be at least 16",
	}}
	p, health, store, _ := newHealthProberTest(t, []repository.HealthProbePair{probePair("strictp", "glm-5")}, refused)

	for i := 0; i < 5; i++ {
		runProberPass(t, p)
	}
	if state := health.CircuitState("strictp", "glm-5"); state != provider.CircuitClosed {
		t.Fatalf("a refused probe must not open the circuit, state = %v", state)
	}
	results, _ := store.ListProbes(context.Background())
	if len(results) != 1 || results[0].Status != "error" || results[0].Error != string(provider.ErrorBadRequest) {
		t.Fatalf("refused probe results = %+v", results)
	}
}

// errOverrideProvider answers Chat with a fixed error.
type errOverrideProvider struct {
	provider.Provider
	err error
}

func (p *errOverrideProvider) Name() string { return p.Provider.Name() }

func (p *errOverrideProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, p.err
}

// Open and half-open circuits belong to the circuit prober — the health
// prober must not touch them (and an unregistered provider is skipped too).
func TestHealthProber_SkipsNonClosedCircuits(t *testing.T) {
	prov := &scriptedProvider{name: "mixed"}
	pairs := []repository.HealthProbePair{
		probePair("mixed", "open-model"),
		probePair("mixed", "half-model"),
		probePair("ghost", "unregistered"),
	}
	p, health, store, _ := newHealthProberTest(t, pairs, prov)
	health.SetRetryAfterBounds(time.Millisecond, 10*time.Millisecond)

	health.RecordPersistentFailure("mixed", "open-model", "model", time.Hour) // open
	health.RecordTransientFailure("mixed", "half-model", 0)
	health.RecordTransientFailure("mixed", "half-model", 0)
	health.RecordTransientFailure("mixed", "half-model", 10*time.Millisecond) // opens, expires fast → half-open
	time.Sleep(30 * time.Millisecond)
	if state := health.CircuitState("mixed", "half-model"); state != provider.CircuitHalfOpen {
		t.Fatalf("fixture broken: half-model = %v, want half_open", state)
	}

	runProberPass(t, p)

	if prov.callCount() != 0 {
		t.Fatalf("no closed pair to probe, but %d chats went out", prov.callCount())
	}
	results, _ := store.ListProbes(context.Background())
	if len(results) != 0 {
		t.Fatalf("skipped pairs must not record results, got %+v", results)
	}
	if state := health.CircuitState("mixed", "open-model"); state != provider.CircuitOpen {
		t.Fatalf("open circuit disturbed by the health prober: %v", state)
	}
}

// One pass carries at most 200 pairs, and a larger set is covered by rotating
// the start offset: 450 pairs need three passes, the last short page wrapping
// the cursor back to the front.
func TestHealthProber_PassCapAndRotation(t *testing.T) {
	prov := &scriptedProvider{name: "okprov"}
	pairs := make([]repository.HealthProbePair, 0, 450)
	for i := 0; i < 450; i++ {
		pairs = append(pairs, probePair("okprov", fmt.Sprintf("m%03d", i)))
	}
	p, _, store, src := newHealthProberTest(t, pairs, prov)

	runProberPass(t, p)
	runProberPass(t, p)
	results, _ := store.ListProbes(context.Background())
	if len(results) != 400 {
		t.Fatalf("two capped passes = %d results, want 400", len(results))
	}
	if src.calls != 2 {
		t.Fatalf("listing calls = %d, want 2", src.calls)
	}

	runProberPass(t, p) // pairs 400..449, short page → offset wraps to 0
	results, _ = store.ListProbes(context.Background())
	if len(results) != 450 {
		t.Fatalf("after the wrapping pass, results = %d, want 450", len(results))
	}

	runProberPass(t, p) // back at the front: 0..199 re-probed, still 450 pairs
	results, _ = store.ListProbes(context.Background())
	if len(results) != 450 {
		t.Fatalf("re-probed pairs must overwrite, not duplicate: %d results", len(results))
	}
}

// An interval below the 60 s floor clamps up: the prober must never hammer
// healthy upstreams faster than the documented minimum.
func TestHealthProber_IntervalClamp(t *testing.T) {
	if p := NewHealthProber(nil, nil, nil, nil, time.Second, nil); p.interval != time.Minute {
		t.Fatalf("interval = %v, want clamped to 60s", p.interval)
	}
	if p := NewHealthProber(nil, nil, nil, nil, 90*time.Second, nil); p.interval != 90*time.Second {
		t.Fatal("an in-range interval must pass through unchanged")
	}
}

// switchSettings is a programmable ProbeSettings: one lock, two values.
type switchSettings struct {
	mu       sync.Mutex
	enabled  bool
	interval time.Duration
}

func (s *switchSettings) get() (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled, s.interval
}

func (s *switchSettings) set(enabled bool, interval time.Duration) {
	s.mu.Lock()
	s.enabled, s.interval = enabled, interval
	s.mu.Unlock()
}

// waitForCalls polls the scripted provider until it has seen at least n
// chats; false on timeout.
func waitForCalls(prov *scriptedProvider, n int) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if prov.callCount() >= n {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// The console's switch applies without a restart. Off at start: no pass,
// however many polls go by. On: a pass at once, then the interval. Off again:
// the scheduled pass is cancelled — no upstream spend after the switch is
// off. A changed interval reschedules from the new value.
func TestHealthProber_RunFollowsTheSwitch(t *testing.T) {
	prov := &scriptedProvider{name: "switchy"}
	p, _, store, _ := newHealthProberTest(t, []repository.HealthProbePair{probePair("switchy", "glm-5")}, prov)
	p.settingsPoll = 10 * time.Millisecond
	p.minInterval = 20 * time.Millisecond
	sw := &switchSettings{enabled: false, interval: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx, sw.get)

	time.Sleep(120 * time.Millisecond) // ~12 polls with the switch off
	if prov.callCount() != 0 {
		t.Fatalf("the switch is off, but %d probes went out", prov.callCount())
	}

	sw.set(true, 20*time.Millisecond)
	if !waitForCalls(prov, 3) {
		t.Fatalf("switched on, but only %d passes followed", prov.callCount())
	}

	sw.set(false, 20*time.Millisecond)
	time.Sleep(60 * time.Millisecond) // the poll has seen "off" by now
	rest := prov.callCount()
	time.Sleep(150 * time.Millisecond)
	if got := prov.callCount(); got != rest {
		t.Fatalf("switched off, but probing went on: %d → %d", rest, got)
	}

	sw.set(true, 10*time.Second)
	if !waitForCalls(prov, rest+1) {
		t.Fatalf("switched back on, but no pass followed (still %d)", prov.callCount())
	}
	// A 10 s interval means the next pass is seconds away: not the ~7 a
	// 20 ms interval would have produced in 150 ms.
	time.Sleep(150 * time.Millisecond)
	if got := prov.callCount(); got > rest+2 {
		t.Fatalf("interval change not applied: %d passes in 150 ms under a 10 s interval", got-rest-1)
	}
	// Every pass landed in the store.
	results, _ := store.ListProbes(context.Background())
	if len(results) != 1 || results[0].Status != "ok" {
		t.Fatalf("probe results = %+v", results)
	}
}

// Retention follows the interval: the store's TTL is three intervals of the
// CURRENT setting, so results of a slow probe outlive their own passes.
func TestRedisProbeStore_RetentionFollowsTheInterval(t *testing.T) {
	s := NewRedisProbeStore(nil, time.Minute)
	if got := time.Duration(s.ttlNanos.Load()); got != 3*time.Minute {
		t.Fatalf("ttl = %v, want 3 intervals (3m)", got)
	}
	s.SetInterval(time.Hour)
	if got := time.Duration(s.ttlNanos.Load()); got != 3*time.Hour {
		t.Fatalf("ttl after SetInterval = %v, want 3h", got)
	}
}
