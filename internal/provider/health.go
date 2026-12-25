package provider

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

type circuitKind int8

const (
	kindTransient circuitKind = iota
	kindPersistent
	// kindQuotaWindow marks an account-pool usage-window circuit (5h / weekly /
	// monthly plan quota exhausted). It behaves like persistent — a success
	// never clears it before expiry — and is tagged so CircuitProber can skip
	// it: a GET /models 200 says nothing about chat quota, so probing it would
	// close the cooldown the upstream is still enforcing.
	kindQuotaWindow
)

// String returns the kind name surfaced by the health snapshot API（管理端熔断视图）.
func (k circuitKind) String() string {
	switch k {
	case kindPersistent:
		return "persistent"
	case kindQuotaWindow:
		return "quota_window"
	}
	return "transient"
}

// CircuitState is a snapshot of a circuit breaker's state (pure read, does not
// affect probeInFlight single-flight semantics). Higher value = more severe.
type CircuitState int8

const (
	CircuitClosed   CircuitState = iota // healthy (no failures or cleared)
	CircuitHalfOpen                     // openUntil expired, awaiting probe outcome
	CircuitOpen                         // blocking (time.Now().Before(openUntil))
)

// String returns the lowercase state name used by the health snapshot API.
func (s CircuitState) String() string {
	switch s {
	case CircuitOpen:
		return "open"
	case CircuitHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

// ProviderHealthSnapshot is a copy of one circuit's state — never a reference
// to internal tracker state.
type ProviderHealthSnapshot struct {
	Provider string
	Model    string
	State    string    // "closed" / "half_open" / "open"
	Kind     string    // "persistent" / "transient" / "quota_window"（打开该电路的失败类别）
	Until    time.Time // cooldown deadline; zero value = none
	// OpenCount is how many times this circuit has opened in a row without an
	// intervening recovery (escalating cooldown factor).
	OpenCount int
	// LastErrorType/LastErrorMessage are the classified error type and upstream
	// message that opened the circuit (set via RecordCause by the fallback engine).
	LastErrorType    string
	LastErrorMessage string
}

// Snapshot returns a copy of every tracked circuit keyed by provider (account
// scope) or provider|model (model scope). Safe for concurrent use.
func (h *HealthTracker) Snapshot() []ProviderHealthSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	out := make([]ProviderHealthSnapshot, 0, len(h.states))
	for k, s := range h.states {
		name, model := k, ""
		if i := strings.LastIndex(k, "|"); i >= 0 {
			name, model = k[:i], k[i+1:]
		}
		snap := ProviderHealthSnapshot{
			Provider:         name,
			Model:            model,
			Kind:             s.kind.String(),
			OpenCount:        s.openCount,
			LastErrorType:    s.lastErrType,
			LastErrorMessage: s.lastErrMsg,
		}
		if s.openUntil.IsZero() {
			snap.State = CircuitClosed.String()
		} else {
			snap.Until = s.openUntil
			if now.Before(s.openUntil) {
				snap.State = CircuitOpen.String()
			} else {
				snap.State = CircuitHalfOpen.String()
			}
		}
		out = append(out, snap)
	}
	return out
}

type circuitState struct {
	kind             circuitKind
	consecutiveFails int
	openUntil        time.Time
	probeInFlight    bool // half-open single-flight gate (C2)
	openCount        int  // consecutive opens without recovery — cooldown escalation factor
	lastErrType      string
	lastErrMsg       string // truncated upstream message (RecordCause)
}

// HealthTracker tracks per-key circuit state. Keys: account scope → provider name;
// model scope → "name|model". The map is process-local; with a CircuitPeer set
// (health_sync.go, docs/design/stateless-scale-out.md §3) the replicas share
// their transitions, so each map holds what the fleet knows.
type HealthTracker struct {
	mu                 sync.Mutex
	states             map[string]*circuitState
	transientThreshold int
	persistentCooldown time.Duration
	transientCooldown  time.Duration
	maxEscalation      time.Duration // cap for the escalating transient cooldown
	retryAfterMin      time.Duration
	retryAfterMax      time.Duration
	// peer shares circuit state with the other replicas; nil = this
	// instance is alone (the default, and the whole story before the
	// replicas could scale out and back).
	peer CircuitPeer
	// leases are the keys this instance holds the fleet-wide probe lease
	// for (see IsHealthyModel), so ClearProbe can give them back even after
	// the circuit's state is gone.
	leases map[string]bool
}

func NewHealthTracker() *HealthTracker {
	return NewHealthTrackerWithConfig(3, 60*time.Second)
}

func NewHealthTrackerWithConfig(failThreshold int, openDuration time.Duration) *HealthTracker {
	if failThreshold <= 0 {
		failThreshold = 3
	}
	if openDuration <= 0 {
		openDuration = 60 * time.Second
	}
	return &HealthTracker{
		states:             make(map[string]*circuitState),
		leases:             make(map[string]bool),
		transientThreshold: failThreshold,
		persistentCooldown: 30 * time.Minute,
		transientCooldown:  openDuration,
		maxEscalation:      5 * time.Minute,
		retryAfterMin:      5 * time.Second,
		retryAfterMax:      5 * time.Minute,
	}
}

// key returns the circuit key for a (name, model, scope) tuple.
func (h *HealthTracker) key(name, model, scope string) string {
	if scope == "model" && model != "" {
		return name + "|" + model
	}
	return name
}

// IsHealthy reports whether the account-level circuit for name is healthy.
// Backward-compatible shim; model-aware callers should use IsHealthyModel.
func (h *HealthTracker) IsHealthy(name string) bool {
	return h.IsHealthyModel(name, "")
}

// IsHealthyModel reports whether (name, model) is healthy, checking both the account
// key and the model key. When an expired (half-open) circuit is found, exactly one
// caller is allowed to probe (probeInFlight); concurrent callers are told unhealthy so
// they fall back instead of stampeding the just-recovered upstream (C2). With a peer
// set, "one caller" means one in the whole fleet: the probe lease for the key is
// taken in Redis, and a replica that cannot take it stands down too.
func (h *HealthTracker) IsHealthyModel(name, model string) bool {
	keys := []string{name}
	if model != "" {
		keys = append(keys, name+"|"+model)
	}
	// Pass 1: any hard block (still open, or expired but another caller is probing)?
	for _, k := range keys {
		if h.blockedOrProbed(k) {
			return false
		}
	}
	// Pass 2: the keys whose cooldown is over. Their lease is taken first,
	// outside the lock: Redis is slow next to a mutex, and nothing above
	// may hold the tracker while the network answers.
	expired := h.expiredKeys(keys)
	leased := make([]string, 0, len(expired))
	for _, k := range expired {
		if h.peer != nil {
			if !h.peer.LeaseProbe(k) {
				h.releaseLeases(leased)
				return false
			}
			leased = append(leased, k)
		}
	}
	// Pass 3: become the probe, unless another caller got there first or the
	// circuit was re-armed under us — then this caller stands down and gives
	// back every lease it took.
	if !h.beginProbes(expired) {
		h.releaseLeases(leased)
		return false
	}
	h.mu.Lock()
	h.leaseHeld(leased)
	h.mu.Unlock()
	return true
}

// expiredKeys lists, of keys, the ones whose cooldown is over — the
// half-open circuits a caller may probe.
func (h *HealthTracker) expiredKeys(keys []string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var expired []string
	now := time.Now()
	for _, k := range keys {
		if s := h.states[k]; s != nil && !s.openUntil.IsZero() && now.After(s.openUntil) {
			expired = append(expired, k)
		}
	}
	return expired
}

// beginProbes marks this caller as the prober of each key whose circuit is
// still expired. It reports false when the caller must stand down: a circuit
// was re-armed (open again) or another caller is probing it by now.
func (h *HealthTracker) beginProbes(keys []string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for _, k := range keys {
		s := h.states[k]
		if s == nil {
			continue // closed meanwhile: nothing to probe
		}
		if now.Before(s.openUntil) || s.probeInFlight {
			return false
		}
	}
	for _, k := range keys {
		if s := h.states[k]; s != nil {
			s.probeInFlight = true
		}
	}
	return true
}

// leaseHeld records that this instance holds the probe lease of each key.
// The caller holds h.mu.
func (h *HealthTracker) leaseHeld(keys []string) {
	for _, k := range keys {
		h.leases[k] = true
	}
}

// releaseLeases gives back the fleet-wide probe lease of each key this
// instance took, and forgets the circuit's local probe mark with it.
func (h *HealthTracker) releaseLeases(keys []string) {
	if len(keys) == 0 {
		return
	}
	h.mu.Lock()
	mine := make([]string, 0, len(keys))
	for _, k := range keys {
		if h.leases[k] {
			delete(h.leases, k)
			mine = append(mine, k)
		}
	}
	h.mu.Unlock()
	if h.peer == nil {
		return
	}
	for _, k := range mine {
		h.peer.ReleaseProbe(k)
	}
}

// blockedOrProbed reports whether key k blocks this caller: still-open, or expired but
// already being probed by another caller.
//
// The read takes the tracker's lock. Every writer — the recorders, beginProbes,
// the fleet sync's ApplyRemote — holds it, and this is the hot path every
// dispatch walks: an unlocked read here raced with all of them. The race
// detector reported it on master for concurrent half-open probes and for the
// fleet sync; past a torn time.Time (a wrong open/closed verdict for one
// request) a map read during a write is a fatal error, not a race warning.
// The lock is held for the map lookup only — no network call happens under
// it (pass 2 takes the Redis lease outside the lock, as before).
func (h *HealthTracker) blockedOrProbed(k string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.states[k]
	if s == nil || s.openUntil.IsZero() {
		return false
	}
	if time.Now().Before(s.openUntil) {
		return true // still open
	}
	return s.probeInFlight // expired half-open: blocked iff someone else is probing
}

// CircuitState returns the worst circuit state across the account and model keys
// for (name, model). PURE READ — it does NOT touch probeInFlight, so callers can
// observe open/half-open without disturbing the single-flight probe gating that
// IsHealthyModel relies on (design §4.3 / P4-3).
func (h *HealthTracker) CircuitState(name, model string) CircuitState {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys := []string{name}
	if model != "" {
		keys = append(keys, name+"|"+model)
	}
	worst := CircuitClosed
	now := time.Now()
	for _, k := range keys {
		s := h.states[k]
		if s == nil || s.openUntil.IsZero() {
			continue
		}
		var st CircuitState
		if now.Before(s.openUntil) {
			st = CircuitOpen
		} else {
			st = CircuitHalfOpen
		}
		if st > worst {
			worst = st
		}
	}
	return worst
}

// RecordSuccess clears the account circuit (backward-compat shim, account-only).
func (h *HealthTracker) RecordSuccess(name string) { h.RecordSuccessModel(name, "") }

// RecordSuccessModel clears the model key unconditionally and the account key only if
// it is transient or half-open. A non-expired persistent account circuit is NEVER
// cleared by a success — this closes the race where a call that passed IsHealthy just
// before another call set a persistent circuit would otherwise wipe that circuit (C1).
// The same guard covers quota-window circuits (same definitive-verdict semantics).
func (h *HealthTracker) RecordSuccessModel(name, model string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if model != "" {
		if _, open := h.states[name+"|"+model]; open {
			delete(h.states, name+"|"+model)
			h.closed(name + "|" + model)
		}
	}
	if s := h.states[name]; s != nil {
		if s.kind != kindTransient && time.Now().Before(s.openUntil) {
			return // persistent / quota-window circuit still active — leave it
		}
		delete(h.states, name)
		h.closed(name)
	}
}

// ForceClear removes the model key and the account key unconditionally — the
// admin "reset circuit" escape hatch (POST /providers/health/reset). Unlike
// RecordSuccessModel it ALSO deletes a non-expired persistent account circuit:
// C1 protects against automatic successes racing a just-set circuit; a manual
// reset is explicit operator intent and is audited at the call site. Safety vs
// in-flight half-open probes: their later ClearProbe no-ops on the missing
// state, and the next real failure re-opens the circuit normally.
func (h *HealthTracker) ForceClear(name, model string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.states, name)
	h.closed(name)
	if model != "" {
		delete(h.states, name+"|"+model)
		h.closed(name + "|" + model)
	}
}

// ForceClearPrefix removes every circuit whose key starts with prefix and
// returns how many. The admin "reset account cooldown" action uses it with an
// account's health key: the account-wide circuit and each of its per-model
// circuits go together — an account is back in rotation for all of its models
// or for none.
func (h *HealthTracker) ForceClearPrefix(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for k := range h.states {
		if strings.HasPrefix(k, prefix) {
			delete(h.states, k)
			h.closed(k)
			n++
		}
	}
	return n
}

// RecordFailure is a backward-compat shim equivalent to a transient failure with no
// Retry-After hint. Kept so existing callers/tests compile (B7).
func (h *HealthTracker) RecordFailure(name string) { h.RecordTransientFailure(name, "", 0) }

// RecordTransientFailure records a transient failure on the ACCOUNT key
// (name). After transientThreshold consecutive failures the circuit opens for
// the transient cooldown (clamped Retry-After if provided). A half-open probe
// failure resets the count.
//
// Failure domains: network/timeout/5xx faults are account-wide signals (the
// account's host or credentials are unhealthy), so they stay account-scoped.
// Rate-limit (429) faults are NOT — see RecordRateLimitFailure.
func (h *HealthTracker) RecordTransientFailure(name, model string, retryAfter time.Duration) {
	_ = model
	h.recordTransientOnKey(name, retryAfter)
}

// RecordRateLimitFailure records a 429/rate-limit failure on the MODEL key
// (name|model) when the failing call targeted a specific upstream model, and
// on the account key otherwise. Rate limits are per-model in practice
// (OpenAI/Anthropic per-model RPM/tier limits): one model's 429s say nothing
// about a sibling model on the same account, so opening the shared account
// circuit falsely rejects healthy traffic (soak1 measured 16,779 collateral
// rejections = 10.84% of normal-flow requests while a fault model on the same
// provider was being rate-limited).
func (h *HealthTracker) RecordRateLimitFailure(name, model string, retryAfter time.Duration) {
	if model == "" {
		h.recordTransientOnKey(name, retryAfter)
		return
	}
	h.recordTransientOnKey(name+"|"+model, retryAfter)
}

// recordTransientOnKey is the shared threshold/open state machine behind
// RecordTransientFailure and RecordRateLimitFailure.
func (h *HealthTracker) recordTransientOnKey(k string, retryAfter time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.states[k]
	if s == nil {
		s = &circuitState{kind: kindTransient}
		h.states[k] = s
	}
	now := time.Now()
	if !s.openUntil.IsZero() && now.After(s.openUntil) {
		// half-open probe failed: re-arm from a fresh count, close but watching.
		s.consecutiveFails = 1
		s.openUntil = time.Time{}
		s.probeInFlight = false
		return
	}
	s.consecutiveFails++
	s.probeInFlight = false
	if s.consecutiveFails >= h.transientThreshold {
		s.kind = kindTransient
		s.openCount++
		var open time.Duration
		if retryAfter > 0 {
			// Upstream sent a Retry-After hint: it knows best, respect it
			// (clamped) without escalating.
			open = h.clampRetryAfter(retryAfter)
		} else {
			open = h.escalatedCooldown(s.openCount)
		}
		s.openUntil = now.Add(open)
		h.opened(k, s)
	}
}

// escalatedCooldown returns the transient cooldown for the n-th consecutive
// open: base × 2^(n-1), capped at maxEscalation. A flapping upstream is
// re-probed progressively less often; the base stays short for fast recovery.
func (h *HealthTracker) escalatedCooldown(openCount int) time.Duration {
	shift := openCount - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 16 {
		shift = 16 // overflow guard; maxEscalation bounds the rest
	}
	d := h.transientCooldown << uint(shift)
	if d <= 0 || d > h.maxEscalation {
		return h.maxEscalation
	}
	return d
}

// RecordPersistentFailure opens the circuit for (name, model, scope) immediately and
// for the full persistent cooldown — persistent failures (quota/billing) are
// definitive and do not wait for a threshold ("one strike").
func (h *HealthTracker) RecordPersistentFailure(name, model, scope string, cooldown time.Duration) {
	if cooldown <= 0 {
		cooldown = h.persistentCooldown
	}
	k := h.key(name, model, scope)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.states[k]
	if s == nil {
		s = &circuitState{}
		h.states[k] = s
	}
	s.kind = kindPersistent
	s.openUntil = time.Now().Add(cooldown)
	s.consecutiveFails = 0
	s.probeInFlight = false
	h.opened(k, s)
}

// recordScopedCooldown opens (or re-arms) exactly ONE circuit for cooldown,
// bypassing the transient threshold: the upstream's verdict is definitive.
// The key is name|model when scope is "model" and model is non-empty, else
// name. Account-pool circuits use it with the synthesized health key
// "<provider>#acc:<id>" (see AccountHealthKey): an exhausted usage window or
// a dead credential opens the account key, a short rate-limit burst opens the
// account|model key — sibling accounts and sibling models stay in service.
// Recovery is the ordinary half-open path: after openUntil the first caller
// probes, and its success clears the key. Callers outside this package go
// through the two exported forms below, one per kind.
func (h *HealthTracker) recordScopedCooldown(name, model, scope string, cooldown time.Duration, kind circuitKind) {
	if cooldown <= 0 {
		cooldown = h.persistentCooldown
	}
	k := h.key(name, model, scope)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.states[k]
	if s == nil {
		s = &circuitState{}
		h.states[k] = s
	}
	s.kind = kind
	s.openUntil = time.Now().Add(cooldown)
	s.consecutiveFails = 0
	s.probeInFlight = false
	h.opened(k, s)
}

// RecordQuotaWindowCooldown opens (or re-arms) exactly one circuit for an
// exhausted plan usage window and tags it quota_window: CircuitProber leaves
// such a circuit alone — a healthy /models list says nothing about chat quota
// — so only a real request after the deadline can close it.
func (h *HealthTracker) RecordQuotaWindowCooldown(name, model, scope string, cooldown time.Duration) {
	h.recordScopedCooldown(name, model, scope, cooldown, kindQuotaWindow)
}

// RecordBurstCooldown opens exactly one circuit for a short rate-limit burst,
// as a transient circuit: an ordinary success clears it.
func (h *HealthTracker) RecordBurstCooldown(name, model, scope string, cooldown time.Duration) {
	h.recordScopedCooldown(name, model, scope, cooldown, kindTransient)
}

// ClearProbe releases the probe lease on both keys. Must be called unconditionally by
// the FallbackEngine after an attempt (success, failure, or context cancellation) to
// guarantee probeInFlight never gets stuck (C2 hardening).
func (h *HealthTracker) ClearProbe(name, model string) {
	h.mu.Lock()
	keys := []string{name}
	if model != "" {
		keys = append(keys, name+"|"+model)
	}
	var leased []string
	for _, k := range keys {
		if s := h.states[k]; s != nil {
			s.probeInFlight = false
		}
		if h.leases[k] {
			leased = append(leased, k)
		}
	}
	h.mu.Unlock()
	h.releaseLeases(leased)
}

func (h *HealthTracker) clampRetryAfter(d time.Duration) time.Duration {
	if d <= 0 {
		return h.transientCooldown
	}
	if d < h.retryAfterMin {
		return h.retryAfterMin
	}
	if d > h.retryAfterMax {
		return h.retryAfterMax
	}
	return d
}

// ResolveCircuit unconditionally clears both keys for (name, model). It is
// called ONLY by the out-of-band CircuitProber, whose dedicated probe is an
// authoritative recovery signal — unlike real traffic, which keeps the C1
// guard (a racing success must not clear a live persistent circuit). This is
// what lets quota/persistent circuits close as soon as the upstream is
// verified healthy again instead of waiting out the full cooldown.
func (h *HealthTracker) ResolveCircuit(name, model string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.states, name)
	h.closed(name)
	if model != "" {
		delete(h.states, name+"|"+model)
		h.closed(name + "|" + model)
	}
}

// RecordCause stores the classified error type and upstream message that
// opened the circuit, so rejections and the health snapshot can explain WHY
// the circuit is open. Called by the fallback engine right after the matching
// Record*Failure. The message is truncated to 200 chars.
func (h *HealthTracker) RecordCause(name, model, errType, msg string) {
	if len(msg) > 200 {
		msg = msg[:200]
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.states[name]; s != nil {
		s.lastErrType, s.lastErrMsg = errType, msg
		h.opened(name, s)
	}
	if model != "" {
		if s := h.states[name+"|"+model]; s != nil {
			s.lastErrType, s.lastErrMsg = errType, msg
			h.opened(name+"|"+model, s)
		}
	}
}

// OpenCircuitDescription returns a human-readable description of the currently
// open circuit for (name, model): "<name> circuit open (last error: <type>:
// <msg>, open for another <n>s)". Empty string when no open circuit exists.
// Used to enrich no-route errors so logs carry the upstream cause.
func (h *HealthTracker) OpenCircuitDescription(name, model string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys := []string{name}
	if model != "" {
		keys = append(keys, name+"|"+model)
	}
	now := time.Now()
	var best *circuitState
	for _, k := range keys {
		s := h.states[k]
		if s == nil || s.openUntil.IsZero() || !now.Before(s.openUntil) {
			continue
		}
		if best == nil || s.openUntil.After(best.openUntil) {
			best = s
		}
	}
	if best == nil {
		return ""
	}
	remaining := time.Until(best.openUntil).Round(time.Second)
	desc := fmt.Sprintf("%s circuit open, reopens in %s", name, remaining)
	if best.lastErrType != "" || best.lastErrMsg != "" {
		desc += fmt.Sprintf(" (last error: %s: %s", best.lastErrType, best.lastErrMsg)
		if best.openCount > 1 {
			desc += fmt.Sprintf(", open #%d", best.openCount)
		}
		desc += ")"
	}
	return desc
}

// SetMaxEscalation sets the cap for the escalating transient cooldown.
func (h *HealthTracker) SetMaxEscalation(d time.Duration) {
	h.mu.Lock()
	h.maxEscalation = d
	h.mu.Unlock()
}

// SetPersistentCooldown sets the cooldown applied to persistent failures.
func (h *HealthTracker) SetPersistentCooldown(d time.Duration) {
	h.mu.Lock()
	h.persistentCooldown = d
	h.mu.Unlock()
}

// SetRetryAfterBounds sets the clamp range for Retry-After on transient failures.
func (h *HealthTracker) SetRetryAfterBounds(min, max time.Duration) {
	h.mu.Lock()
	h.retryAfterMin = min
	h.retryAfterMax = max
	h.mu.Unlock()
}

// UpdateConfig updates the transient threshold and cooldown (existing signature, used
// by the startup path and the resilience refresh loop).
func (h *HealthTracker) UpdateConfig(failThreshold int, openDuration time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if failThreshold > 0 {
		h.transientThreshold = failThreshold
	}
	if openDuration > 0 {
		h.transientCooldown = openDuration
	}
}
