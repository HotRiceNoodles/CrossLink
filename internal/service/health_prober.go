package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/redis/go-redis/v9"
)

// HealthProber is the slow-cycle counterpart of CircuitProber (000141 design
// §5): instead of watching OPEN circuits it watches the channels that are
// still HEALTHY, sending each enabled text mapping one 1-token "hi" chat per
// pass so a channel degrades out of rotation before real traffic finds out.
//
// The outcome handling is deliberately asymmetric. A SUCCESS only records the
// probe result — a "hi" succeeding says nothing about long requests, so
// RecordSuccess* is never called and the real traffic's failure count is not
// reset. A FAILURE records like a real attempt would (rate-limit → the model
// key with its Retry-After, everything else → transient), so consecutive
// probe failures open the circuit through the ordinary threshold. Probes
// never write usage rows and never touch budget or latency statistics — the
// call is real upstream spend, which is exactly why the prober defaults to
// off and the deployment opts in.
type HealthProber struct {
	health   *provider.HealthTracker
	registry *provider.Registry
	rows     HealthProberPairSource
	secrets  ProberSecretResolver // nil = keys pass through unresolved
	interval time.Duration
	store    ProbeStore // nil = probe once, keep no results

	// settingsPoll and minInterval are the production cadence and floor;
	// tests shorten them to watch the switch act.
	settingsPoll time.Duration
	minInterval  time.Duration

	// offset rotates the start of each pass's 200-pair window so a mapping
	// set larger than one pass is covered over consecutive passes. Touched
	// only by the Run/ProbeOnce goroutine (one prober, one driver).
	offset int
}

// HealthProberPairSource is the slice of ProviderModelCRUDRepo the prober
// needs: the active text mappings joined with their provider row, one page
// (limit, offset) per pass.
type HealthProberPairSource interface {
	ListHealthProbePairs(ctx context.Context, limit, offset int) ([]repository.HealthProbePair, error)
}

// Probe boundaries — see the type doc for why the bounds are what they are.
const (
	// healthProbeMinInterval keeps the slow cycle slow: the prober spends real
	// upstream money and quota.
	healthProbeMinInterval = 60 * time.Second
	healthProbeTimeout     = 10 * time.Second
	// healthProbeFirstPassDelay is how long after start the first pass runs:
	// past boot-time churn (registry sync, migrations), not a whole interval.
	healthProbeFirstPassDelay = 15 * time.Second
	// healthProbeConcurrency bounds the burst one pass puts on upstreams
	// (smaller than CircuitProber's: this prober hits HEALTHY channels, so
	// its traffic is pure overhead).
	healthProbeConcurrency = 4
	// healthProbePassCap is the per-pass pair cap; a larger set is covered by
	// rotating the start offset (ListHealthProbePairs is deterministically
	// ordered).
	healthProbePassCap = 200
	// healthProbeResultTTLScale keeps the "last probe" visible for a few
	// missed passes before Redis forgets it.
	healthProbeResultTTLScale = 3
	// healthProbeSettingsPoll is how often Run re-reads the console's switch
	// and interval — the same cadence as the other resilience refresh loops.
	healthProbeSettingsPoll = 30 * time.Second
)

// NewHealthProber clamps the interval to the 60 s minimum. A nil store means
// results are dropped after logging — only sensible in tests.
func NewHealthProber(
	health *provider.HealthTracker,
	registry *provider.Registry,
	rows HealthProberPairSource,
	secrets ProberSecretResolver,
	interval time.Duration,
	store ProbeStore,
) *HealthProber {
	if interval < healthProbeMinInterval {
		interval = healthProbeMinInterval
	}
	return &HealthProber{
		health:       health,
		registry:     registry,
		rows:         rows,
		secrets:      secrets,
		interval:     interval,
		store:        store,
		settingsPoll: healthProbeSettingsPoll,
		minInterval:  healthProbeMinInterval,
	}
}

// ProbeSettings reports the console's switch and interval as they are right
// now.
type ProbeSettings func() (enabled bool, interval time.Duration)

// Run probes on the interval until ctx is cancelled. The switch and the
// interval are re-read from settings between passes and on a slow poll, so a
// change in the console applies without a restart: turning the probe on
// starts a pass at once, turning it off cancels the scheduled one (a pass
// already in flight finishes — it is one 1-token request). The first pass of
// the process comes shortly after start rather than a whole interval later:
// at the default five minutes the health view would otherwise stay empty that
// long.
func (p *HealthProber) Run(ctx context.Context, settings ProbeSettings) {
	current := func() (bool, time.Duration) {
		on, interval := true, p.interval
		if settings != nil {
			on, interval = settings()
		}
		if interval < p.minInterval {
			interval = p.minInterval
		}
		return on, interval
	}
	on, interval := current()
	// The store keeps a result for three intervals: a longer interval must
	// not outlive its own results.
	retain := func(d time.Duration) {
		if s, ok := p.store.(interface{ SetInterval(time.Duration) }); ok {
			s.SetInterval(d)
		}
	}
	retain(interval)

	watch := time.NewTicker(p.settingsPoll)
	defer watch.Stop()
	var (
		pass  <-chan time.Time
		timer *time.Timer
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	schedule := func(d time.Duration) {
		if timer != nil {
			timer.Stop()
		}
		timer = time.NewTimer(d)
		pass = timer.C
	}
	cancel := func() {
		timer = nil // dropped with its channel: nothing stale to drain
		pass = nil
	}
	if on {
		schedule(healthProbeFirstPassDelay)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-pass:
			pass = nil // one pass per arming
			p.ProbeOnce(ctx)
			if on {
				schedule(interval)
			}
		case <-watch.C:
			nextOn, nextInterval := current()
			if nextInterval != interval {
				interval = nextInterval
				retain(interval)
				if on {
					schedule(interval)
				}
			}
			switch {
			case nextOn && !on:
				on = true
				schedule(0) // no boot-time churn to wait out
			case !nextOn && on:
				on = false
				cancel()
			}
		}
	}
}

// ProbeOnce runs one pass — exported for tests and manual triggers.
func (p *HealthProber) ProbeOnce(ctx context.Context) {
	pairs, err := p.rows.ListHealthProbePairs(ctx, healthProbePassCap, p.offset)
	if err != nil {
		slog.Warn("health prober: listing probe pairs failed", "error", err)
		return
	}
	// A short page means the list was consumed: wrap so the next pass starts
	// from the front instead of pinning at an offset past the end.
	if len(pairs) < healthProbePassCap {
		p.offset = 0
	} else {
		p.offset += healthProbePassCap
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, healthProbeConcurrency)
	for _, pair := range pairs {
		if !p.probeable(pair) {
			continue
		}
		wg.Add(1)
		select {
		case sem <- struct{}{}: // bounded: at most healthProbeConcurrency probes in flight
		case <-ctx.Done(): // stop waiting for a slot on shutdown; no parked goroutines
			wg.Done()
			return
		}
		go func(pair repository.HealthProbePair) {
			defer wg.Done()
			defer func() { <-sem }()
			p.probeOne(ctx, pair)
		}(pair)
	}
	wg.Wait()
}

// probeable reports whether this pass may chat the pair: registered adapter,
// provider's own key (plan pools serve with their accounts' keys, so the row
// key is not the traffic key), and a CLOSED circuit — open / half-open belong
// to the circuit prober, and the worst state across the account and model
// keys keeps account-scope and quota-window circuits out of the prober's way.
func (p *HealthProber) probeable(pair repository.HealthProbePair) bool {
	if _, ok := p.registry.Get(pair.ProviderName); !ok {
		return false
	}
	if provider.PlanEnabled(pair.ExtraConfig) {
		return false
	}
	return p.health.CircuitState(pair.ProviderName, pair.Model) == provider.CircuitClosed
}

func (p *HealthProber) probeOne(ctx context.Context, pair repository.HealthProbePair) {
	pctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()

	apiKey := pair.APIKey
	if p.secrets != nil {
		resolved, err := p.secrets.Resolve(pctx, apiKey)
		if err != nil {
			slog.Warn("health prober: secret resolution failed", "provider", pair.ProviderName, "error", err)
			return
		}
		apiKey = resolved
	}
	prov, ok := p.registry.Get(pair.ProviderName)
	if !ok {
		return // unregistered between the listing and the probe
	}

	maxTokens := 1
	req := &domain.OpenAIRequest{
		Model:     pair.Model,
		MaxTokens: &maxTokens,
		Messages:  []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}
	start := time.Now()
	_, err := prov.Chat(pctx, req, apiKey)
	latency := time.Since(start).Milliseconds()
	if ctx.Err() != nil {
		return // the pass itself is shutting down — record nothing
	}

	result := ProbeResult{
		Provider:  pair.ProviderName,
		Model:     pair.Model,
		LatencyMs: latency,
		At:        time.Now().Unix(),
	}
	if err == nil {
		// Success NEVER calls RecordSuccess*: "hi" succeeding proves the key
		// and endpoint answer, not that long requests would — resetting the
		// failure count here would wipe what real traffic just taught us.
		result.Status = "ok"
		p.record(ctx, result)
		return
	}
	errType := provider.ClassifyError(err)
	// A probe that never got an answer (canceled, unclassifiable) is not
	// evidence of a failure. A 400 is the PROBE's fault, not the channel's:
	// a model that refuses a 1-token "hi" may serve real traffic fine, so it
	// must not count toward the circuit — the result still says the channel
	// could not be probed.
	if errType == "" {
		return
	}
	result.Error = string(errType)
	if errType == provider.ErrorBadRequest {
		result.Status = "error"
		p.record(ctx, result)
		return
	}
	if errType == provider.ErrorRateLimit {
		// Rate limits are per-model: open the MODEL circuit, not the shared
		// account circuit (isolation — see RecordRateLimitFailure).
		result.Status = "rate_limited"
		p.health.RecordRateLimitFailure(pair.ProviderName, pair.Model, retryAfterFrom(err))
	} else {
		result.Status = "error"
		p.health.RecordTransientFailure(pair.ProviderName, pair.Model, retryAfterFrom(err))
	}
	p.record(ctx, result)
}

func (p *HealthProber) record(ctx context.Context, r ProbeResult) {
	if p.store == nil {
		return
	}
	if err := p.store.SaveProbe(ctx, r); err != nil {
		slog.Warn("health prober: saving probe result failed", "provider", r.Provider, "model", r.Model, "error", err)
	}
}

// ProbeResult is the latest outcome of one (provider, model) pair's probe —
// exactly what the console's resilience page renders per channel.
type ProbeResult struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Status    string `json:"status"` // "ok" | "error" | "rate_limited"
	LatencyMs int64  `json:"latency_ms"`
	At        int64  `json:"at"` // unix seconds
	// Error is the short sanitized failure type ("timeout", "rate_limit",
	// …), never a message body.
	Error string `json:"error,omitempty"`
}

// ProbeStore keeps the latest probe result per (provider, model) pair so the
// admin handler can read it without Redis. Implementations: RedisProbeStore
// (multi-instance) and MemoryProbeStore (no-Redis deployments).
type ProbeStore interface {
	SaveProbe(ctx context.Context, r ProbeResult) error
	ListProbes(ctx context.Context) ([]ProbeResult, error)
}

// healthProbeKeyPrefix sits in the cl: namespace beside the other service
// state keys (cl:cache:*, cl:video:*).
const healthProbeKeyPrefix = "cl:health:probe:"

// RedisProbeStore stores one key per pair, TTL 3× the probe interval, and
// lists newest first. The TTL follows the interval when the console changes
// it (SetInterval, called by the prober).
type RedisProbeStore struct {
	rdb *redis.Client
	// ttlNanos is written by the prober's goroutine and read on every save.
	ttlNanos atomic.Int64
}

func NewRedisProbeStore(rdb *redis.Client, interval time.Duration) *RedisProbeStore {
	s := &RedisProbeStore{rdb: rdb}
	s.SetInterval(interval)
	return s
}

func (s *RedisProbeStore) SetInterval(interval time.Duration) {
	s.ttlNanos.Store(int64(healthProbeResultTTLScale * interval))
}

func probeKey(r ProbeResult) string {
	return healthProbeKeyPrefix + r.Provider + "|" + r.Model
}

func (s *RedisProbeStore) SaveProbe(ctx context.Context, r ProbeResult) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, probeKey(r), b, time.Duration(s.ttlNanos.Load())).Err()
}

func (s *RedisProbeStore) ListProbes(ctx context.Context) ([]ProbeResult, error) {
	out := make([]ProbeResult, 0, 16)
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, healthProbeKeyPrefix+"*", 500).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			b, err := s.rdb.Get(ctx, k).Bytes()
			if err != nil {
				continue // expired between SCAN and GET
			}
			var r ProbeResult
			if json.Unmarshal(b, &r) == nil {
				out = append(out, r)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	sortProbeResultsNewestFirst(out)
	return out, nil
}

// MemoryProbeStore is the no-Redis fallback: same latest-per-pair semantics
// in process memory (per-instance, like the circuit state itself).
type MemoryProbeStore struct {
	mu     sync.Mutex
	latest map[string]ProbeResult
}

func NewMemoryProbeStore() *MemoryProbeStore {
	return &MemoryProbeStore{latest: make(map[string]ProbeResult)}
}

func (s *MemoryProbeStore) SaveProbe(_ context.Context, r ProbeResult) error {
	s.mu.Lock()
	s.latest[r.Provider+"|"+r.Model] = r
	s.mu.Unlock()
	return nil
}

func (s *MemoryProbeStore) ListProbes(_ context.Context) ([]ProbeResult, error) {
	s.mu.Lock()
	out := make([]ProbeResult, 0, len(s.latest))
	for _, r := range s.latest {
		out = append(out, r)
	}
	s.mu.Unlock()
	sortProbeResultsNewestFirst(out)
	return out, nil
}

func sortProbeResultsNewestFirst(rs []ProbeResult) {
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].At != rs[j].At {
			return rs[i].At > rs[j].At
		}
		return strings.Compare(rs[i].Provider+"|"+rs[i].Model, rs[j].Provider+"|"+rs[j].Model) < 0
	})
}
