package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/secret"
)

// ErrNoActiveProvider is returned by Resolve when the model EXISTS with
// enabled mappings, but every candidate was filtered out at request time —
// typically because all of its providers' circuits are open, or tier/registry
// gating removed them. This is a TEMPORARY server-side condition: clients
// should retry (HTTP 503), not treat the model as unknown (404, reserved for
// the plain "no provider found" case).
var ErrNoActiveProvider = errors.New("no active provider")

// ErrResolveDegraded is returned when the mapping lookup itself failed (DB
// unreachable / pool exhausted): the model is NOT unknown — the gateway
// cannot answer right now. Maps to 503, never 404.
var ErrResolveDegraded = errors.New("resolve degraded")

// ErrResolveContention is returned when the model-mapping generation kept
// changing during a bounded resolve retry: the resolver cannot pin a result
// to a generation and refuses to cache or serve one (M1). Temporary by
// nature — clients should retry, like ErrResolveDegraded.
var ErrResolveContention = errors.New("resolve contention")

// ErrSecretUnopenable rides on an ErrNoActiveProvider when every route of a
// model was left out because its stored key could not be opened with the
// active encryption key: the same 503 class, but not a condition a retry
// cures — the operator has to restore the key. It lets the handler tell the
// two apart. Such a provider is either registered and dropped as a candidate,
// or was never registered at all, startup and the registry sync having
// skipped it: both come back as this.
var ErrSecretUnopenable = errors.New("stored provider secret cannot be opened")

// ErrModelNotFound is returned by Resolve when no mapping is registered for
// the model at all. A fact about the request, not a condition of the gateway:
// the next retry gets the same answer. ModelNotFoundError carries the name.
var ErrModelNotFound = errors.New("no provider found for model")

// ModelNotFoundError is Resolve's answer for a model nothing is mapped to.
type ModelNotFoundError struct{ Model string }

func (e *ModelNotFoundError) Error() string { return ErrModelNotFound.Error() + ": " + e.Model }
func (e *ModelNotFoundError) Unwrap() error { return ErrModelNotFound }

type Resolver struct {
	registry       *provider.Registry
	repo           ProviderModelRepo
	aliasResolver  AliasResolver
	health         *provider.HealthTracker
	cache          sync.Map
	ttl            time.Duration
	strategies     map[StrategyName]RoutingStrategy
	latencySvc     LatencyProvider
	activeTracker  ActiveRequestsProvider
	secretResolver *secret.SecretResolver
	// pricer applies the mappings' pricing rules (time windows, tiers) as
	// routes leave the resolver. nil = list prices, the Community default.
	// Set via SetRoutePricer — NewResolver keeps its positional signature.
	pricer RoutePricer
	// P4 (v5.1 D-1): health-score closure for cache-hit reordering. nil = legacy
	// binary IsHealthyModel filter only. Set via SetHealthScoreFn (Setter, NOT
	// NewResolver — overlay capability_test.go calls NewResolver positionally).
	healthFn HealthScoreFn
	// routeMetricsCache: per-provider short TTL (2s) cache of the latency /
	// active-request snapshots the cache-hit path hands to the strategies
	// (least_latency / least_busy read them), so re-selecting per request
	// costs at most one metrics burst per 2s per provider.
	routeMetricsCache sync.Map // key providerName -> *routeMetrics
	// resolveLookupTimeout: r78 availability bound on a resolve's DB round
	// trip (nanoseconds; atomic so SetResolveTimeout needs no lock on
	// the read path). Set via SetResolveTimeout — NewResolver keeps its
	// positional signature (overlay capability_test.go calls it positionally).
	resolveTimeout atomic.Int64
	// healthScoreCache: per-(provider,model) short TTL (2s) cache of health scores
	// so the cache-hit hot path doesn't do N Redis reads per request. Bounded
	// staleness (≤2s) is far better than the 30s resolver cache alone.
	healthScoreCache sync.Map // key "pn|pm" -> *healthScoreCacheEntry
	// degraded: BOUNDED negative cache for ErrResolveDegraded per (model,org).
	// Without it, a DB outage turns EVERY request into a fresh mapping query
	// through a pool that cannot dial — the query failure storm observed in
	// the ladder campaigns (cap3: 345k 503s, each one a DB attempt plus a
	// usage write). One failure suppresses further lookups for a short window.
	// Bounded (degradedCacheCap) with lazy expiry on read AND insert-time
	// sweeping — unbounded (model,org) churn must not accumulate.
	degradedMu sync.Mutex
	degraded   map[string]time.Time // cacheKey -> suppressed-until
	// probes: per-key single-flight for the uncached resolve. Cold start or the
	// instant a degradation window expires would otherwise let N concurrent
	// requests query the DB together; one probe runs, the rest share its
	// outcome.
	probesMu sync.Mutex
	probes   map[string]*resolveProbe
	// M1 write-invalidation barrier: epoch increments on every invalidation;
	// cache publishes and degraded-negative-cache writes are guarded under
	// invalidationMu against the epoch the query started on, so an in-flight
	// query that read the DB before an invalidation can neither backfill
	// stale mappings nor suppress the next generation's lookups (the race the
	// unconditional cache.Store used to lose).
	invalidationMu sync.Mutex
	epoch          atomic.Uint64
	// Plan pool and wildcard passthrough (design §6, §7.3), wired through
	// SetAccountPool. accountCache: provider id -> *accountPool; wildcardCache:
	// org id -> *wildcardEntry. Both are cleared by invalidateWhere and
	// published under the same epoch barrier as the mapping cache.
	accountCache  sync.Map
	wildcardCache sync.Map
	poolFlights   flightGroup[*accountPool]
	accounts      AccountPoolSource
	quota         *AccountQuotaTracker
	cooldowns     AccountCooldownReader
	affinity      *AccountAffinity
	// Directed allocations of the pool's accounts (000140), wired through
	// SetAccountAllocations; nil = every account is shared.
	allocations     AccountAllocationSource
	allocUsage      *AccountAllocationTracker
	wildcardFlights flightGroup[[]wildcardRule]
	// exactMiss is a BOUNDED negative cache of (model, org) pairs that have no
	// exact mapping. A model served only by a wildcard rule can never be
	// cached under its own name (the names are the clients' to invent — an
	// unbounded cache would be an OOM vector), so without this every one of
	// its requests would re-query the mapping table.
	exactMiss   map[string]time.Time // cacheKey -> suppressed-until
	exactMissMu sync.Mutex
	// ruleEngine evaluates the routing rules (000141) as a request resolves:
	// it may rewrite the target model and/or pin the request to a compute
	// zone. nil = no rules (the default and the Community build without
	// wiring); SetRuleEngine keeps NewResolver positional.
	ruleEngine *RuleEngine
}

// exactMissCap bounds the negative cache, like degradedCacheCap.
var exactMissCap = 8192

// resolveDegradedTTL bounds how long a resolve-degradation negative-cache
// entry suppresses DB lookups. Short on purpose: after the DB recovers,
// traffic sees at most this much extra 503 latency.
var resolveDegradedTTL = 3 * time.Second

// degradedCacheCap bounds the negative cache. Keys are "model:orgID"; 8192
// entries is far beyond any real model/org fan-out and costs < 1MB.
var degradedCacheCap = 8192

// resolveProbe is one in-flight uncached resolve for a key; late arrivals
// wait on done and reuse result/err verbatim. cancelled marks an outcome
// produced by the OWNER's request cancellation — it carries no verdict about
// DB health and must not be cached or treated as degradation.
type resolveProbe struct {
	done      chan struct{}
	result    []*RouteResult
	err       error
	cancelled bool
}

// cacheEntry is one resolved mapping set for a (model, org). It holds the
// PRE-selection pool: the routing strategy is run for every request, cache
// hits included (serveFromCache). Caching a post-selection order would instead
// replay one request's pick for the whole TTL — every strategy degenerated
// into "first route of the cached order" for all but the cache-filling request.
type cacheEntry struct {
	candidates   []RouteCandidate
	strategyName StrategyName
	expire       time.Time
}

// routeMetrics is a cached per-provider latency / active-request snapshot.
type routeMetrics struct {
	latency float64
	active  int64
	expire  time.Time
}

const routeMetricsTTL = 2 * time.Second

// healthScoreCacheEntry is a cached HealthScore result with a short TTL.
type healthScoreCacheEntry struct {
	score  float64
	expire time.Time
}

// SetHealthScoreFn injects the health-score closure used to demote unhealthy
// routes on cache hit (P4.4b). nil disables health-aware demotion; selection
// falls back to the binary IsHealthyModel filter (pre-P4 behavior).
func (r *Resolver) SetHealthScoreFn(fn HealthScoreFn) { r.healthFn = fn }

// CachedHealthScoreFn returns a health-score closure backed by the resolver's
// 2s per-(provider, model) cache, or nil when no scorer is wired. Strategies
// run on every request (cache hits included), so they must be handed THIS
// closure rather than the raw scorer: their filterByHealth would otherwise
// cost up to three Redis reads per primary per request.
func (r *Resolver) CachedHealthScoreFn() HealthScoreFn {
	if r.healthFn == nil {
		return nil
	}
	return r.cachedHealthScore
}

const healthScoreCacheTTL = 2 * time.Second

type ProviderModelRepo interface {
	FindByModelName(ctx context.Context, modelName string, orgID int64) ([]model.ProviderModel, error)
}

type ActiveRequestsProvider interface {
	Get(ctx context.Context, providerName string) int64
}

type RouteResult struct {
	Provider       provider.Provider
	ProviderModel  string
	InputPrice     float64
	OutputPrice    float64
	ProviderRow    *model.Provider
	RetryConfig    provider.RetryConfig
	FallbackModels []string
	FallbackConfig FallbackConfig
	ExtraConfig    json.RawMessage
	// P4: carried from RouteCandidate so the resolver cache-hit path can
	// re-derive effective-weight ordering without re-querying the DB.
	Weight   int
	Priority int
	// context window of the provider model, nil = unknown
	MaxContext *int
	// Modality (图片方案 P3, design §5.2): the endpoint family this mapping
	// declares — "" = unclassified (kept everywhere; zero-break legacy), an
	// explicit value is a hard gate (see FilterRoutesByModality).
	Modality string
	// M3.2/P3: model-level extension controls parsed from the mapping's
	// extra_config (validated at write time by ValidateModelExtensionConfig).
	// RequestOverrides: admin injection/override of allowed generation params
	// (wins over client-sent values per the M3.2 priority order).
	// AllowedExtensions: dialect params this route opts in to forwarding.
	RequestOverrides  map[string]any
	AllowedExtensions []string
	// ModelID is the provider_models.id behind this route (0 for a route not
	// built from a mapping). Pricing is the rule state that produced
	// InputPrice / OutputPrice; nil = the mapping's list prices.
	ModelID int64
	Pricing *pricing.RoutePrice
	// ThinkingDialect is the mapping's extra_config.thinking_dialect: the wire
	// form in which the upstream reads the thinking on/off switch (one of
	// admission.ThinkingDialects). "" = none declared. Applied per candidate
	// by service.ApplyRouteRequestOverrides.
	ThinkingDialect string
	// ForwardTopK is the mapping's extra_config.forward_top_k: forward an
	// Anthropic-inbound top_k to this upstream's OpenAI wire. Off by default —
	// a strict OpenAI-compatible upstream refuses the parameter. Applied per
	// candidate by service.ApplyRouteRequestOverrides.
	ForwardTopK bool
	// PlanConfig is the provider's plan-pool section (extra_config), parsed
	// when the mapping was resolved. nil on a route built elsewhere: no pool.
	PlanConfig *provider.PlanConfig
	// Plan-pool expansion (design §7.3); non-zero only on account routes.
	AccountID   int64 // 0 = not an account route
	AccountName string
	IsPlanPool  bool
	// AffinityHit: this route is the account the session is bound to.
	AffinityHit bool
	// AccountState is the account's standing when the pool was expanded;
	// HardLimited and CooledDown routes are skipped without an attempt.
	AccountState AccountAvailability
	// AccountQuota is the account's local quota config: its defaults steer a
	// cooldown when the upstream's limit error carries no reset hint.
	AccountQuota model.AccountQuotaConfig
	// AccountUsage is the account's tracked usage when the pool was expanded.
	// A quota error that does not name its window is attributed to the window
	// this snapshot shows as the closest to its limit.
	AccountUsage    AccountUsage
	PoolMaxSwitches int
	// UpstreamHeaders is the merged provider + account header policy.
	UpstreamHeaders *provider.UpstreamHeaderPolicy
	// Allocation is the directed allocation an account route serves under for
	// this caller (migration 000140); nil = none. Its monthly share is charged
	// when the request settles.
	Allocation *model.ProviderAccountAllocation
	// PrevAPIKey / PrevKeyUntil carry the key a rotation replaced (on the
	// provider's own routes and on account routes alike): until the deadline,
	// the fallback engine retries with it when the upstream refuses the
	// current key.
	PrevAPIKey   string
	PrevKeyUntil time.Time
	// Routing trace (000141, design routing-rules-and-channel-strategies.md
	// §3.4): the rule that shaped this request and the compute zone it is
	// pinned to. Stamped per request by Resolver.applyZonePin on copies, so
	// a shared single-flight result is never written to. Empty zone = free.
	RoutingRuleID   int64
	RoutingRuleName string
	RoutingZone     string
}

// PreviousKey returns the key a rotation replaced when it may still stand in
// for the current one at now.
func (r *RouteResult) PreviousKey(now time.Time) (string, bool) {
	if r.PrevAPIKey == "" || r.PrevKeyUntil.IsZero() || !now.Before(r.PrevKeyUntil) {
		return "", false
	}
	return r.PrevAPIKey, true
}

// HealthKey is the circuit name the route's attempts are recorded under: the
// account's synthesized key on an account route, the provider name otherwise.
func (r *RouteResult) HealthKey() string {
	if r.AccountID > 0 {
		return provider.AccountHealthKey(r.Provider.Name(), r.AccountID)
	}
	return r.Provider.Name()
}

// ApplyUpstreamHeaders attaches the route's header policy to ctx for one
// upstream call. The outermost transport (headerOverrideTransport) applies
// it; a route without a policy returns ctx unchanged.
func (r *RouteResult) ApplyUpstreamHeaders(ctx context.Context) context.Context {
	if r.UpstreamHeaders == nil {
		return ctx
	}
	return provider.ContextWithUpstreamHeaders(ctx, r.UpstreamHeaders)
}

func NewResolver(
	registry *provider.Registry,
	repo ProviderModelRepo,
	health *provider.HealthTracker,
	strategies map[StrategyName]RoutingStrategy,
	latencySvc LatencyProvider,
	activeTracker ActiveRequestsProvider,
	secretResolver *secret.SecretResolver,
	aliasResolver AliasResolver,
) *Resolver {
	r := &Resolver{
		registry:       registry,
		repo:           repo,
		aliasResolver:  aliasResolver,
		health:         health,
		ttl:            30 * time.Second,
		strategies:     strategies,
		latencySvc:     latencySvc,
		activeTracker:  activeTracker,
		secretResolver: secretResolver,
		degraded:       make(map[string]time.Time),
		exactMiss:      make(map[string]time.Time),
		probes:         make(map[string]*resolveProbe),
	}
	r.resolveTimeout.Store(int64(2 * time.Second))
	return r
}

// SetResolveTimeout bounds the resolver's DB round trip (r78
// availability fix: reach the degraded negative-cache / typed-503 path fast
// instead of holding the single-flight probe for the driver dial timeout).
// Wiring: gateway.resolve_lookup_timeout.
func (r *Resolver) SetResolveTimeout(d time.Duration) {
	if d > 0 {
		r.resolveTimeout.Store(int64(d))
	}
}

// SetRuleEngine installs the routing-rule engine. nil (the default) turns
// rules off: Resolve then behaves exactly as before, and the rules cannot
// cost a request anything.
func (r *Resolver) SetRuleEngine(e *RuleEngine) {
	r.ruleEngine = e
}

func (r *Resolver) Resolve(ctx context.Context, modelName string, orgID int64) ([]*RouteResult, error) {
	// A NUL byte in a model name is no route. PostgreSQL refuses to even look
	// for it (SQLSTATE 22021), and that one failed read used to be taken as
	// the mapping directory being down: answered 503 with a Retry-After, and
	// the name marked degraded. It is the unknown model it is.
	if strings.ContainsRune(modelName, 0) {
		return nil, &ModelNotFoundError{Model: strings.ReplaceAll(modelName, string(rune(0)), "")}
	}
	// Rules run before the lookup (design §3.4): the first match may rewrite
	// the target model, and its pin — or a guardrail's, which landed on the
	// same state holder earlier in the chain — filters the routes below.
	target := modelName
	decision := RoutingDecision{}
	if r.ruleEngine != nil {
		decision = r.ruleEngine.Decide(ctx, modelName, orgID)
		if decision.Action == model.RuleActionRewriteModel && decision.Target != "" {
			target = decision.Target
		}
	}
	routes, err := r.resolveTarget(ctx, target, orgID)
	if err != nil {
		return nil, err
	}
	return r.applyZonePin(ctx, target, decision, routes)
}

// resolveTarget is the lookup half of Resolve — the alias resolver first,
// then the plain mapping caches — applied to the rule engine's target. Both
// halves funnel here, so a zone pin filters alias members the same way it
// filters a directly mapped model.
func (r *Resolver) resolveTarget(ctx context.Context, modelName string, orgID int64) ([]*RouteResult, error) {
	// Alias resolution is delegated to the injected AliasResolver (nil in
	// Community). Aliases are resolved per-request (never cached) so member/health
	// changes take effect immediately — see design §4.3.
	if r.aliasResolver != nil {
		if routes, err, isAlias := r.aliasResolver.ResolveAlias(ctx, modelName, orgID); isAlias {
			return routes, err
		}
	}
	return r.resolveModel(ctx, modelName, orgID)
}

// applyZonePin applies the request's zone pin (000141, design §3.4) to one
// resolve outcome: with a pin only the channels labelled with that zone
// remain, and every surviving route is a COPY stamped with the rule and the
// zone. Copies are mandatory — the single-flight probe shares one
// []*RouteResult between concurrent waiters, and a guardrail/rule trace is
// per request, so a shared route is never written to. A pinned model with no
// channel in the zone is refused (ErrZoneUnavailable): a pinned request
// fails rather than leaks outside the zone.
func (r *Resolver) applyZonePin(ctx context.Context, modelName string, decision RoutingDecision, routes []*RouteResult) ([]*RouteResult, error) {
	zone, zoneRuleID, zoneRule := ZonePinFrom(ctx)
	// The ledger's rule trace (RoutingDecision.Trace); the resolver reads the
	// pin off the request, where a memoized decision may predate a later pin.
	trace := traceRule(decision, zone, zoneRuleID, zoneRule)
	if zone == "" {
		// Free to go anywhere; only a decision's trace is added, per request.
		if trace.RuleID == 0 || len(routes) == 0 {
			return routes, nil
		}
		stamped := make([]*RouteResult, len(routes))
		for i, rt := range routes {
			cp := *rt
			cp.RoutingRuleID, cp.RoutingRuleName = trace.RuleID, trace.Rule
			stamped[i] = &cp
		}
		return stamped, nil
	}
	kept := routes[:0:0]
	for _, rt := range routes {
		if rt != nil && rt.ProviderRow != nil && rt.ProviderRow.ComputeZone == zone {
			kept = append(kept, rt)
		}
	}
	if len(kept) == 0 {
		// The rule that pinned: the guardrail names itself (ruleID 0,
		// "guardrail:<name>"), a routing rule is the decision's.
		rule := zoneRule
		if rule == "" {
			rule = decision.RuleName
		}
		return nil, fmt.Errorf("%w: model %s has no channel labelled %q (rule %s)", ErrZoneUnavailable, modelName, zone, rule)
	}
	out := make([]*RouteResult, len(kept))
	for i, rt := range kept {
		cp := *rt
		cp.RoutingZone = zone
		cp.RoutingRuleID, cp.RoutingRuleName = trace.RuleID, trace.Rule
		out[i] = &cp
	}
	return out, nil
}

// resolveModel is Resolve without the alias step: a real model name resolved
// through the caches. The capability alias resolver calls it for its members, so
// a member named like another alias is looked up as a plain model — no recursion.
// Routes leave here already priced (see priceRoutes).
func (r *Resolver) resolveModel(ctx context.Context, modelName string, orgID int64) ([]*RouteResult, error) {
	routes, err := r.resolveModelUnpriced(ctx, modelName, orgID)
	if err != nil {
		return nil, err
	}
	r.priceRoutes(ctx, routes)
	return routes, nil
}

// priceRoutes applies the mappings' pricing rules to the routes of one
// request, in place. Every later consumer of the route — the budget
// reservation, the handlers' settlement, the response-cache snapshot — reads
// InputPrice / OutputPrice off this object, so they all quote the rule price
// without knowing about rules. A rule load failure quotes the list price:
// pricing must never fail a request.
func (r *Resolver) priceRoutes(ctx context.Context, routes []*RouteResult) {
	p := r.pricer
	if p == nil || len(routes) == 0 {
		return
	}
	now := time.Now()
	// The context tier is decided on the request's estimated prompt size
	// here and re-run with the actual tokens at settlement (Reprice).
	estimate := pricing.InputEstimate(ctx)
	for _, rt := range routes {
		if rt == nil || rt.ModelID <= 0 {
			continue
		}
		rp, err := p.PriceRoute(ctx, rt.ModelID, rt.InputPrice, rt.OutputPrice, now)
		if err != nil {
			slog.Debug("pricing rules unavailable; list price quoted", "mapping_id", rt.ModelID, "error", err)
			continue
		}
		if rp == nil {
			continue
		}
		in, out, _ := rp.Price(estimate)
		rt.InputPrice, rt.OutputPrice, rt.Pricing = in, out, rp
	}
}

func (r *Resolver) resolveModelUnpriced(ctx context.Context, modelName string, orgID int64) ([]*RouteResult, error) {
	cacheKey := fmt.Sprintf("%s:%d", modelName, orgID)
	// Degradation negative-cache: while a recent mapping-lookup failure
	// suppresses DB access, answer 503 from memory instead of re-dialing a
	// failing pool per request.
	if err := r.degradedError(cacheKey, modelName); err != nil {
		return nil, err
	}
	if routes, err, hit := r.serveFromCache(ctx, cacheKey, modelName); hit {
		return routes, err
	}

	// M1: the probe key carries the mapping generation (epoch) captured at
	// query start — requests arriving after an invalidation must not join a
	// probe whose outcome may predate the change; they start a fresh probe
	// against the new generation.
	e := r.epoch.Load()
	probeKey := fmt.Sprintf("%s#%d", cacheKey, e)

	// Single-flight the uncached probe per key: cold start and the instant a
	// degradation window expires would otherwise stampede the DB with N
	// concurrent identical queries. The probe owner runs the uncached resolve
	// and publishes; everyone else waits and reuses the outcome verbatim.
	//
	// The caching/degradation policy runs INSIDE the probe, before the
	// outcome is published (close(done)) and before the probe unregisters —
	// so a post-completion arrival sees the caches already filled and never
	// starts a second query (the tail race the owner-side Store used to lose).
	return r.probeResolve(ctx, probeKey, func(pctx context.Context) ([]*RouteResult, error) {
		// Tail-race guard: an earlier probe may have completed (and filled
		// either cache) between this caller's checks and its probe
		// registration. The new owner re-checks both before touching the DB
		// so the stampede stays collapsed at one real query.
		if derr := r.degradedError(cacheKey, modelName); derr != nil {
			return nil, derr
		}
		if routes, cerr, hit := r.serveFromCache(ctx, cacheKey, modelName); hit {
			return routes, cerr
		}
		// M1 bounded re-resolve loop: when an invalidation races this query,
		// retry once on the new generation; continuous churn returns a typed
		// contention error instead of looping, caching stale routes, or
		// serving a result from an unpinnable generation.
		for attempt := 0; ; attempt++ {
			plan, err := r.resolvePlan(pctx, modelName, orgID)
			if err != nil {
				// Negative-cache ONLY the degradation case (the DB lookup
				// itself failed on the DB's merits), and only on the
				// generation the query started on — an old query's failure
				// must not suppress the next generation's lookups. Cancellations
				// come back as raw ctx errors from resolvePlan and must
				// NOT poison the negative cache.
				if errors.Is(err, ErrResolveDegraded) {
					r.markDegradedIfEpoch(cacheKey, e)
				}
				return nil, err
			}
			r.invalidationMu.Lock()
			cur := r.epoch.Load()
			if cur == e {
				// A wildcard-only plan is never cached under the model name:
				// the names are the clients' to invent (see exactMiss).
				if !plan.wildcardOnly {
					r.cache.Store(cacheKey, &cacheEntry{
						candidates:   plan.candidates,
						strategyName: plan.strategyName,
						expire:       time.Now().Add(r.ttl),
					})
				}
				r.invalidationMu.Unlock()
				r.clearDegraded(cacheKey)
				routes, xerr := r.expandAccountPool(pctx, plan.selectRoutes(pctx, r))
				if xerr != nil {
					return nil, xerr
				}
				return routes, nil
			}
			r.invalidationMu.Unlock()
			if attempt >= 1 {
				return nil, fmt.Errorf("%w: model %s mapping changed repeatedly during resolve", ErrResolveContention, modelName)
			}
			e = cur // re-resolve once against the new generation
		}
	})
}

// markDegradedIfEpoch records the degradation negative-cache entry only when
// the mapping generation is unchanged since the query started (M1).
func (r *Resolver) markDegradedIfEpoch(cacheKey string, e uint64) {
	r.invalidationMu.Lock()
	defer r.invalidationMu.Unlock()
	if r.epoch.Load() != e {
		return
	}
	r.markDegraded(cacheKey)
}

// serveFromCache answers from a fresh cache entry, or reports hit=false when
// none exists. Extracted from the Resolve fast path so the single-flight
// probe owner can re-check it as a tail-race guard.
//
// The entry holds the pre-selection candidate pool, so the routing strategy
// runs again for THIS request (see cacheEntry) instead of replaying the order
// chosen when the entry was filled.
func (r *Resolver) serveFromCache(ctx context.Context, cacheKey, modelName string) ([]*RouteResult, error, bool) {
	v, ok := r.cache.Load(cacheKey)
	if !ok {
		return nil, nil, false
	}
	entry := v.(*cacheEntry)
	if !time.Now().Before(entry.expire) {
		r.cache.Delete(cacheKey)
		return nil, nil, false
	}
	candidates := entry.candidates
	// Filter out circuit-open providers via a PURE READ (healthAllows →
	// CircuitState). Resolve must NOT use IsHealthyModel here: it claims the
	// half-open probe lease (probeInFlight), and the FallbackEngine re-checks
	// IsHealthyModel before each attempt — it would see the lease Resolve
	// just claimed, skip the provider, and never run the attempt whose
	// deferred ClearProbe releases it. The leaked lease then permanently
	// filters the provider out of Resolve ("no available route for model"
	// deadlock).
	if r.health != nil {
		healthy := make([]RouteCandidate, 0, len(candidates))
		for _, c := range candidates {
			if r.healthAllows(c.Provider.Name(), c.ProviderModel) {
				healthy = append(healthy, c)
			}
		}
		if len(healthy) == 0 {
			// All cached providers circuit-open: serve the REJECTION from
			// the cached mappings instead of falling through to the DB.
			// The previous fallthrough re-queried provider_models for EVERY
			// rejected request — an upstream outage under load became a DB
			// query storm (measured in soak r2: 178k slow provider_models
			// queries at ~200ms each saturated Postgres, exhausting its
			// connections and cascading into resolve-degraded errors).
			// Circuit state is still checked live per request (pure read
			// above); mapping edits invalidate this cache explicitly.
			return nil, r.unroutableFromCache(modelName, candidatesToRouteResults(candidates)), true
		}
		candidates = healthy
	}
	if len(candidates) == 0 {
		// Unreachable for entries Resolve stores (resolvePlan returns at
		// least one candidate); an empty entry must never answer as a hit.
		return nil, nil, false
	}
	routes, err := r.expandAccountPool(ctx, r.applyStrategy(ctx, r.prepareCandidates(ctx, candidates), entry.strategyName))
	return routes, err, true
}

// probeResolve runs fn for cacheKey at most once among concurrent callers.
// Cancellation semantics (review directive): every caller brings its own ctx —
//   - a WAITER whose ctx is cancelled returns immediately instead of pinning
//     the request on someone else's probe;
//   - an OWNER whose ctx is cancelled mid-probe publishes a cancelled
//     (non-verdict) outcome and unregisters; live waiters retry once rather
//     than inheriting a foreign cancellation, and nothing about the DB is
//     cached or marked degraded from a cancellation.
func (r *Resolver) probeResolve(ctx context.Context, cacheKey string, fn func(context.Context) ([]*RouteResult, error)) ([]*RouteResult, error) {
	for attempt := 0; ; attempt++ {
		r.probesMu.Lock()
		if p, ok := r.probes[cacheKey]; ok {
			r.probesMu.Unlock()
			select {
			case <-p.done:
				if p.cancelled && attempt == 0 && ctx.Err() == nil {
					// Owner was cancelled — DB verdict unknown. Become the
					// next owner once instead of propagating the foreign
					// cancellation (bounded retry: a second cancellation
					// falls through to the caller).
					continue
				}
				// A copy per waiter: the owner and everyone who waited for its
				// probe used to be handed the very same routes, and a route is
				// priced in place for the request that holds it (priceRoutes,
				// Reprice) — concurrent waiters of a cold-start resolve wrote
				// each other's prices.
				return copyRoutes(p.result), p.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		p := &resolveProbe{done: make(chan struct{})}
		r.probes[cacheKey] = p
		r.probesMu.Unlock()

		result, err := fn(ctx)
		if ctx.Err() != nil && err != nil {
			// Owner cancelled with no usable outcome: publish a cancelled
			// (non-verdict) outcome so current waiters return promptly; live
			// waiters/next arrivals re-probe instead of inheriting it. A
			// SUCCESSFUL result stands even when the ctx fired late — it is
			// a real verdict (this keeps e.g. pre-cancelled playground
			// requests whose repo ignores ctx recording their usage).
			//
			// Ordering (review fix): UNREGISTER BEFORE PUBLISHING. With
			// close(done) first, a woken waiter could loop, re-read the SAME
			// still-registered cancelled probe, burn its single retry on it,
			// and return the owner's ctx error. With the registration gone
			// before done closes, a retrying waiter cannot find this probe
			// again: it becomes the next owner and probes with its own ctx.
			p.cancelled = true
			p.result, p.err = nil, err
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				p.err = fmt.Errorf("%w: %v", context.Canceled, err)
			}
			r.forgetProbe(cacheKey, p)
			close(p.done)
			return nil, p.err
		}
		p.result, p.err = result, err
		// Same unregister-before-publish ordering as the cancel branch: the
		// registration is gone before waiters can wake, so a post-completion
		// arrival always observes the caches (filled above by fn's policy)
		// instead of finding a finished-but-registered probe.
		r.forgetProbe(cacheKey, p)
		close(p.done)
		return result, err
	}
}

// copyRoutes returns a caller's own copy of a probe outcome: one shallow copy
// per route, the way applyZonePin stamps one. The request-only state lives in
// the route's own fields (prices, Pricing, the rule and zone trace); what the
// copies share — the provider row, the plan config, the overrides — is read-only
// past the resolver.
func copyRoutes(routes []*RouteResult) []*RouteResult {
	if routes == nil {
		return nil
	}
	out := make([]*RouteResult, len(routes))
	for i, rt := range routes {
		if rt != nil {
			cp := *rt
			out[i] = &cp
		}
	}
	return out
}

func (r *Resolver) forgetProbe(cacheKey string, p *resolveProbe) {
	r.probesMu.Lock()
	if cur, ok := r.probes[cacheKey]; ok && cur == p {
		delete(r.probes, cacheKey)
	}
	r.probesMu.Unlock()
}

// markDegraded suppresses lookups for cacheKey for one TTL window. The map is
// bounded: at cap, expired entries are swept first, then arbitrary entries
// are evicted — unbounded (model,org) churn must not accumulate memory.
func (r *Resolver) markDegraded(cacheKey string) {
	r.degradedMu.Lock()
	defer r.degradedMu.Unlock()
	if len(r.degraded) >= degradedCacheCap {
		now := time.Now()
		for k, until := range r.degraded {
			if now.After(until) {
				delete(r.degraded, k)
			}
		}
		for k := range r.degraded {
			if len(r.degraded) < degradedCacheCap {
				break
			}
			delete(r.degraded, k)
		}
	}
	r.degraded[cacheKey] = time.Now().Add(resolveDegradedTTL)
}

func (r *Resolver) clearDegraded(cacheKey string) {
	r.degradedMu.Lock()
	delete(r.degraded, cacheKey)
	r.degradedMu.Unlock()
}

// degradedError returns the cached degradation error for cacheKey when a
// recent failure suppressed lookups, or nil when lookups should proceed.
// Expired entries are removed lazily on read.
func (r *Resolver) degradedError(cacheKey, modelName string) error {
	now := time.Now()
	r.degradedMu.Lock()
	until, ok := r.degraded[cacheKey]
	if ok {
		if now.After(until) {
			delete(r.degraded, cacheKey)
			ok = false
		}
	}
	r.degradedMu.Unlock()
	if !ok {
		return nil
	}
	return fmt.Errorf("%w: query model mappings for model %s: recently failed (suppressed %s)", ErrResolveDegraded, modelName, time.Until(until).Round(time.Millisecond))
}

// routePlan is one resolved mapping set: the route candidates (secrets
// resolved) and the strategy that orders them. Resolve caches the plan so a
// cache hit can run selectRoutes for its own request.
type routePlan struct {
	candidates   []RouteCandidate
	strategyName StrategyName
	// wildcardOnly: the model has no exact mapping and was served by a
	// wildcard rule alone. Such a plan must never be cached under the model
	// name (see Resolver.exactMiss).
	wildcardOnly bool
}

func (p *routePlan) selectRoutes(ctx context.Context, r *Resolver) []*RouteResult {
	return r.applyStrategy(ctx, p.candidates, p.strategyName)
}

// resolvePlan is the lookup half of a resolve — the DB query and the
// candidate filtering — without the selection step (routePlan.selectRoutes).
func (r *Resolver) resolvePlan(ctx context.Context, modelName string, orgID int64) (*routePlan, error) {
	// r78 availability bound: an unreachable DB previously held this probe
	// (and every request waiting on the single-flight) for the full driver
	// dial timeout before the degraded negative-cache kicked in. Bounding the
	// lookup reaches the SAME degraded/typed-503 path fast. Caller
	// cancellation is still distinguished from OUR deadline below.
	lt := r.resolveTimeout.Load()
	if lt <= 0 {
		lt = int64(2 * time.Second)
	}
	cacheKey := fmt.Sprintf("%s:%d", modelName, orgID)
	e := r.epoch.Load()

	models, knownMiss, err := r.exactModels(ctx, modelName, orgID, cacheKey, time.Duration(lt))
	if err != nil {
		// A cancelled caller says NOTHING about DB health — return the raw
		// cancellation so callers neither negative-cache nor report this as
		// a degradation (a healthy DB must not be suppressed because one
		// request went away mid-query). Our OWN lookup deadline, however, is
		// DB-health evidence exactly like a query error.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: query model mappings for model %s (bounded %s): %v", ErrResolveDegraded, modelName, time.Duration(lt), err)
	}
	exact := len(models) > 0
	if !knownMiss {
		if exact {
			r.forgetExactMiss(cacheKey)
		} else {
			// Only on the generation the query started on (M1): a miss read
			// before an invalidation added the mapping must not suppress it.
			r.invalidationMu.Lock()
			if r.epoch.Load() == e {
				r.rememberExactMiss(cacheKey)
			}
			r.invalidationMu.Unlock()
		}
	}
	// Wildcard rules back the exact mappings up (design §6.1): a model with
	// no mapping of its own is served by them alone, a model with mappings
	// gets them as fallbacks. The rules are cached per org, so after the
	// first load this is an in-memory match.
	fromWildcard := map[int64]bool{}
	rules, werr := r.wildcardRules(ctx, orgID, e)
	if werr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: query wildcard mappings for model %s (bounded %s): %v", ErrResolveDegraded, modelName, time.Duration(lt), werr)
	}
	models = mergeWildcard(models, wildcardTargets(rules, modelName), fromWildcard)
	if len(models) == 0 {
		return nil, &ModelNotFoundError{Model: modelName}
	}

	// Filter active models with registered providers
	candidates, rejected := r.classifyMappings(models)
	var openCircuits []string
	for _, rj := range rejected {
		if rj.Detail != "" {
			openCircuits = append(openCircuits, rj.Detail)
		}
	}
	if len(candidates) == 0 {
		// A provider whose stored key cannot be opened is never registered —
		// RegisterProvidersFromDB and the registry sync both skip it — so its
		// mappings drop out above as unregistered, and the one cause here that
		// neither a retry nor a circuit timer clears went unsaid.
		if leftOut, every := r.unopenableUnregistered(ctx, rejected); every {
			return nil, unopenablePlanError(modelName, leftOut)
		}
		if len(openCircuits) > 0 {
			// Carry the upstream cause (error type + message recorded when the
			// circuit opened) into logs and the client-facing rejection.
			return nil, fmt.Errorf("%w for model: %s (%s)", ErrNoActiveProvider, modelName, strings.Join(openCircuits, "; "))
		}
		return nil, fmt.Errorf("%w for model: %s", ErrNoActiveProvider, modelName)
	}

	// Determine strategy from first candidate. One that is not registered
	// (e.g. an overlay strategy under a community build) falls back to
	// weighted_random at selection time (applyStrategy).
	strategyName := StrategyName(candidates[0].RoutingStrategy)
	if strategyName == "" {
		strategyName = StrategyWeightedRandom
	}

	// Build route candidates with runtime metrics
	type candidateMeta struct {
		latency float64
		active  int64
	}
	meta := make([]candidateMeta, len(candidates))
	var wg sync.WaitGroup
	for i, m := range candidates {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			if r.latencySvc != nil {
				meta[idx].latency = r.latencySvc.GetAvgLatency(ctx, name)
			}
			if r.activeTracker != nil {
				meta[idx].active = r.activeTracker.Get(ctx, name)
			}
		}(i, m.Provider.Name)
	}
	wg.Wait()

	var routeCandidates []RouteCandidate
	for i, m := range candidates {
		p, ok := r.registry.Get(m.Provider.Name)
		if !ok {
			continue
		}
		ec := parseExtraConfig(json.RawMessage(m.ExtraConfig))
		// A wildcard row forwards the requested name upstream unless it names
		// a concrete target; it is a fallback behind any exact mapping.
		target, weight, clientModel := m.ProviderModel, m.Weight, m.ModelName
		if fromWildcard[m.ID] {
			clientModel = modelName
			if target == "" || IsWildcardModelName(target) {
				target = modelName
			}
			if exact {
				weight = 0
			}
		}
		routeCandidates = append(routeCandidates, RouteCandidate{
			Provider:       p,
			ProviderModel:  target,
			ProviderRow:    &m.Provider,
			InputPrice:     m.InputPrice,
			OutputPrice:    m.OutputPrice,
			Weight:         weight,
			Priority:       m.Priority,
			MaxContext:     m.MaxContext,
			Modality:       m.Modality,
			ModelID:        m.ID,
			ModelName:      clientModel,
			AvgLatencyMs:   meta[i].latency,
			ActiveRequests: meta[i].active,
			CanaryPercent:  ec.CanaryPercent,
			RetryConfig: provider.RetryConfig{
				NumRetries:   ec.NumRetries,
				BackoffType:  ec.BackoffType,
				InitialMs:    ec.InitialMs,
				MaxBackoffMs: ec.MaxBackoffMs,
			},
			FallbackModels: ec.FallbackModels,
			FallbackCfg:    ec.Fallback,
			ExtraConfig:    json.RawMessage(m.ExtraConfig),

			RequestOverrides:  ec.RequestOverrides,
			AllowedExtensions: ec.AllowedExtensions,
			ThinkingDialect:   ec.ThinkingDialect,
			ForwardTopK:       ec.ForwardTopK,
			PlanConfig:        provider.ParsePlanConfig(m.Provider.ExtraConfig),
		})
	}

	if len(routeCandidates) == 0 {
		return nil, fmt.Errorf("%w for model: %s", ErrNoActiveProvider, modelName)
	}

	// Resolve secrets in route candidates. A candidate whose stored key
	// cannot be opened is LEFT OUT of the plan, not carried unresolved: its
	// ciphertext would travel upstream as the credential, turning a local
	// key problem into upstream auth failures and handing the stored blob
	// to whoever sits at the far end. prepareAccount drops such an account
	// the same way.
	if r.secretResolver != nil {
		kept := routeCandidates[:0]
		leftOut := 0
		for i := range routeCandidates {
			rc := routeCandidates[i]
			if rc.ProviderRow == nil || rc.ProviderRow.APIKey == "" {
				kept = append(kept, rc)
				continue
			}
			resolved, err := r.secretResolver.Resolve(ctx, rc.ProviderRow.APIKey)
			if err != nil {
				slog.Error("secret resolution failed, leaving provider out", "provider", rc.ProviderRow.Name, "error", err)
				leftOut++
				continue
			}
			providerCopy := *rc.ProviderRow
			providerCopy.APIKey = resolved
			// The key a rotation replaced is resolved the same way and carried
			// on the route, not on the row, so nothing but the fallback reads it.
			if providerCopy.PrevKeyActive(time.Now()) {
				if prev, err := r.secretResolver.Resolve(ctx, providerCopy.PrevAPIKey); err != nil {
					slog.Warn("previous key cannot be resolved, not kept as fallback", "provider", providerCopy.Name, "error", err)
				} else {
					rc.PrevAPIKey, rc.PrevKeyUntil = prev, *providerCopy.PrevKeyUntil
				}
			}
			rc.ProviderRow = &providerCopy
			kept = append(kept, rc)
		}
		if len(kept) == 0 {
			return nil, unopenablePlanError(modelName, leftOut)
		}
		routeCandidates = kept
	}

	return &routePlan{candidates: routeCandidates, strategyName: strategyName, wildcardOnly: !exact}, nil
}

// unopenablePlanError is the refusal for a model whose routes were all left
// out for a stored key the active encryption key cannot open.
func unopenablePlanError(modelName string, leftOut int) error {
	return fmt.Errorf("%w (%w) for model: %s: %d provider(s) left out, restore the key the data was written with (CL_ENCRYPTION_KEY, or the previous key in CL_PREVIOUS_ENCRYPTION_KEY)",
		ErrNoActiveProvider, ErrSecretUnopenable, modelName, leftOut)
}

// unopenableUnregistered looks at the mappings classifyMappings dropped only
// for a provider missing from the registry, and asks of each whether its
// stored key is why: it returns how many routes that accounts for, and
// whether it accounts for all of them (false when none was dropped as
// unregistered). A provider missing for any other reason — its key opens —
// keeps the generic refusal. Runs only on a request that is already refused.
func (r *Resolver) unopenableUnregistered(ctx context.Context, rejected []RejectedMapping) (leftOut int, every bool) {
	if r.secretResolver == nil {
		return 0, false
	}
	unregistered := 0
	seen := make(map[string]bool)
	for _, rj := range rejected {
		if rj.Reason != RejectProviderUnregistered {
			continue
		}
		unregistered++
		_, err := r.secretResolver.Resolve(ctx, rj.Model.Provider.APIKey)
		if err == nil {
			continue
		}
		leftOut++
		if name := rj.Model.Provider.Name; !seen[name] {
			seen[name] = true
			slog.Error("provider is not in the registry and its stored key cannot be opened, leaving its routes out", "provider", name, "error", err)
		}
	}
	return leftOut, unregistered > 0 && leftOut == unregistered
}

// exactModels loads the model's exact mappings over the DB, or — when a
// recent lookup found none — reports the negative cache's verdict without
// touching the DB (knownMiss = true).
func (r *Resolver) exactModels(ctx context.Context, modelName string, orgID int64, cacheKey string, timeout time.Duration) (models []model.ProviderModel, knownMiss bool, err error) {
	if r.exactMissFresh(cacheKey) {
		return nil, true, nil
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	models, err = r.repo.FindByModelName(lctx, modelName, orgID)
	cancel()
	return models, false, err
}

// healthAllows is Resolve's health filter: a pure CircuitState read that only
// excludes still-OPEN circuits. Half-open (expired) circuits pass so the
// FallbackEngine can claim the probe lease (single-flight, C2) and release it
// via the deferred ClearProbe in attemptNonStream/attemptStream. Resolve never
// claims the lease itself — a lease claimed here is never released (the engine
// would see it and skip the provider), deadlocking the model's routes.
// unroutableFromCache builds the ErrNoActiveProvider rejection for a model
// whose cached mappings are all circuit-open, carrying the recorded upstream
// cause (in-memory health read — no DB access).
func (r *Resolver) unroutableFromCache(modelName string, results []*RouteResult) error {
	var open []string
	if r.health != nil {
		for _, rr := range results {
			if d := r.health.OpenCircuitDescription(rr.Provider.Name(), rr.ProviderModel); d != "" {
				open = append(open, d)
			}
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("%w for model: %s (%s)", ErrNoActiveProvider, modelName, strings.Join(open, "; "))
	}
	return fmt.Errorf("%w for model: %s", ErrNoActiveProvider, modelName)
}

func (r *Resolver) healthAllows(name, model string) bool {
	if r.health == nil {
		return true
	}
	return r.health.CircuitState(name, model) != provider.CircuitOpen
}

// CandidateRejectReason is why the resolver dropped one of a model's mappings.
// The capability runtime view reports the values verbatim — treat them as API
// surface.
type CandidateRejectReason string

const (
	RejectMappingDisabled      CandidateRejectReason = "mapping_disabled"
	RejectProviderDisabled     CandidateRejectReason = "provider_disabled"
	RejectProviderUnregistered CandidateRejectReason = "provider_unregistered"
	RejectCircuitOpen          CandidateRejectReason = "circuit_open"
	RejectTierRestricted       CandidateRejectReason = "tier_restricted"
)

// RejectedMapping is one mapping classifyMappings dropped.
type RejectedMapping struct {
	Model  model.ProviderModel
	Reason CandidateRejectReason
	// Detail is the recorded cause of the open circuit (RejectCircuitOpen only).
	Detail string
}

// classifyMappings applies the resolve filters to one model's mappings and
// returns the routable ones next to everything dropped, with the reason. A pure
// read: circuit state is sampled through healthAllows, the probe lease is never
// claimed. Shared by resolvePlan, which keeps only the candidates, and by the
// capability runtime view, which reports the rejects.
func (r *Resolver) classifyMappings(models []model.ProviderModel) (candidates []model.ProviderModel, rejected []RejectedMapping) {
	for _, m := range models {
		if m.Status != 1 {
			rejected = append(rejected, RejectedMapping{Model: m, Reason: RejectMappingDisabled})
			continue
		}
		if m.Provider.Status != 1 {
			rejected = append(rejected, RejectedMapping{Model: m, Reason: RejectProviderDisabled})
			continue
		}
		if _, ok := r.registry.Get(m.Provider.Name); !ok {
			rejected = append(rejected, RejectedMapping{Model: m, Reason: RejectProviderUnregistered})
			continue
		}
		if !r.healthAllows(m.Provider.Name, m.ProviderModel) {
			rj := RejectedMapping{Model: m, Reason: RejectCircuitOpen}
			if d := r.health.OpenCircuitDescription(m.Provider.Name, m.ProviderModel); d != "" {
				rj.Detail = d
			}
			rejected = append(rejected, rj)
			continue
		}
		if meta := provider.GetAdapterMeta(m.Provider.AdapterType); meta != nil && meta.MinimumTier != "" {
			if !tierSufficient(license.G().CurrentTier(), meta.MinimumTier) {
				rejected = append(rejected, RejectedMapping{Model: m, Reason: RejectTierRestricted})
				continue
			}
		}
		candidates = append(candidates, m)
	}
	return candidates, rejected
}

// Invalidate removes cached entries. Call this when model mappings change.
// M1: the epoch is bumped under the same lock that deletes entries, closing
// the in-flight backfill race — a resolve that queried the DB before this
// invalidation can no longer Store its (now stale) result afterwards.
func (r *Resolver) Invalidate() {
	r.invalidateWhere(func(string) bool { return true })
}

// InvalidateModel removes the cached entries of one model name across all
// orgs — the targeted form used by the M1 cross-instance invalidate_model
// notification. Cache keys are "model:orgID"; the model name is matched by
// parsing at the LAST colon so model names that themselves contain ':' cannot
// interfere with each other (no bare prefix matching).
func (r *Resolver) InvalidateModel(name string) {
	r.invalidateWhere(func(k string) bool {
		i := strings.LastIndexByte(k, ':')
		return i >= 0 && k[:i] == name
	})
}

func (r *Resolver) invalidateWhere(match func(string) bool) {
	r.invalidationMu.Lock()
	r.epoch.Add(1)
	r.cache.Range(func(key, _ any) bool {
		if s, ok := key.(string); ok && match(s) {
			r.cache.Delete(key)
		}
		return true
	})
	// The auxiliary caches follow the same predicate under the same barrier:
	// a full invalidation drops everything, a model-targeted one drops that
	// model's negative entry (its mapping may have been created).
	r.wildcardCache.Range(func(key, _ any) bool {
		if id, ok := key.(int64); ok && match(wildcardCacheKey(id)) {
			r.wildcardCache.Delete(key)
		}
		return true
	})
	r.accountCache.Range(func(key, _ any) bool {
		if id, ok := key.(int64); ok && match(accountCacheKey(id)) {
			r.accountCache.Delete(key)
		}
		return true
	})
	r.exactMissMu.Lock()
	for k := range r.exactMiss {
		if match(k) {
			delete(r.exactMiss, k)
		}
	}
	r.exactMissMu.Unlock()
	r.invalidationMu.Unlock()
}

func wildcardCacheKey(orgID int64) string { return "wildcard:" + strconv.FormatInt(orgID, 10) }

func accountCacheKey(providerID int64) string { return "accounts:" + strconv.FormatInt(providerID, 10) }

// rememberExactMiss records that a (model, org) has no exact mapping, for one
// resolver TTL. The map is bounded like the degradation cache: at the cap,
// expired entries are swept first, then arbitrary ones.
func (r *Resolver) rememberExactMiss(cacheKey string) {
	r.exactMissMu.Lock()
	defer r.exactMissMu.Unlock()
	if len(r.exactMiss) >= exactMissCap {
		now := time.Now()
		for k, until := range r.exactMiss {
			if now.After(until) {
				delete(r.exactMiss, k)
			}
		}
		for k := range r.exactMiss {
			if len(r.exactMiss) < exactMissCap {
				break
			}
			delete(r.exactMiss, k)
		}
	}
	r.exactMiss[cacheKey] = time.Now().Add(r.ttl)
}

// exactMissFresh reports whether a recent lookup found no exact mapping for
// the key. Expired entries are removed lazily on read.
func (r *Resolver) exactMissFresh(cacheKey string) bool {
	r.exactMissMu.Lock()
	until, ok := r.exactMiss[cacheKey]
	if ok && time.Now().After(until) {
		delete(r.exactMiss, cacheKey)
		ok = false
	}
	r.exactMissMu.Unlock()
	return ok
}

func (r *Resolver) forgetExactMiss(cacheKey string) {
	r.exactMissMu.Lock()
	delete(r.exactMiss, cacheKey)
	r.exactMissMu.Unlock()
}

// prepareCandidates readies cached candidates for one selection: it copies
// them (the cached pool is shared by every request and never mutated),
// refreshes the latency / active-request snapshots the latency- and
// load-aware strategies read, and demotes health=0 primaries.
func (r *Resolver) prepareCandidates(ctx context.Context, candidates []RouteCandidate) []RouteCandidate {
	out := make([]RouteCandidate, len(candidates))
	copy(out, candidates)
	r.refreshRouteMetrics(ctx, out)
	r.demoteOnHealth(out)
	return out
}

// refreshRouteMetrics updates each candidate's latency / active-request
// snapshot in place. Both are Redis reads per provider, so they go through a
// 2s per-provider cache: re-selecting on every cache hit costs at most one
// burst per 2s per provider instead of two reads per candidate per request.
// A single candidate has nothing to choose between and skips the reads.
func (r *Resolver) refreshRouteMetrics(ctx context.Context, candidates []RouteCandidate) {
	if (r.latencySvc == nil && r.activeTracker == nil) || len(candidates) < 2 {
		return
	}
	now := time.Now()
	// provider name -> candidate indexes waiting on a fresh snapshot
	pending := make(map[string][]int)
	for i, c := range candidates {
		if v, ok := r.routeMetricsCache.Load(c.Provider.Name()); ok {
			if m, ok := v.(*routeMetrics); ok && now.Before(m.expire) {
				candidates[i].AvgLatencyMs, candidates[i].ActiveRequests = m.latency, m.active
				continue
			}
		}
		pending[c.Provider.Name()] = append(pending[c.Provider.Name()], i)
	}
	if len(pending) == 0 {
		return
	}
	names := make([]string, 0, len(pending))
	for name := range pending {
		names = append(names, name)
	}
	fetched := make([]routeMetrics, len(names))
	var wg sync.WaitGroup
	for k, name := range names {
		wg.Add(1)
		go func(k int, name string) {
			defer wg.Done()
			if r.latencySvc != nil {
				fetched[k].latency = r.latencySvc.GetAvgLatency(ctx, name)
			}
			if r.activeTracker != nil {
				fetched[k].active = r.activeTracker.Get(ctx, name)
			}
		}(k, name)
	}
	wg.Wait()
	expire := time.Now().Add(routeMetricsTTL)
	for k, name := range names {
		m := fetched[k]
		m.expire = expire
		r.routeMetricsCache.Store(name, &m)
		for _, i := range pending[name] {
			candidates[i].AvgLatencyMs, candidates[i].ActiveRequests = m.latency, m.active
		}
	}
}

// demoteOnHealth moves primaries whose cached health score is 0 into the
// fallback pool for this selection only. Doing it here keeps the P4.4b
// guarantee — a demoted route is never picked while a healthy one exists —
// independent of whether the strategy was wired with a health scorer.
func (r *Resolver) demoteOnHealth(candidates []RouteCandidate) {
	if r.healthFn == nil || len(candidates) < 2 {
		return
	}
	for i := range candidates {
		if candidates[i].Weight > 0 && r.cachedHealthScore(candidates[i].Provider.Name(), candidates[i].ProviderModel) <= 0 {
			candidates[i].Weight = 0
		}
	}
}

// applyStrategy orders candidates for ONE request: the strategy picks the
// first route and arranges the rest (the remaining primaries, then the
// fallback pool) — the same shape the uncached path has always produced. An
// unregistered strategy (e.g. an overlay strategy under a community build)
// falls back to weighted_random; with no strategy at all the candidates are
// only split into that shape.
func (r *Resolver) applyStrategy(ctx context.Context, candidates []RouteCandidate, name StrategyName) []*RouteResult {
	strategy := r.strategies[name]
	if strategy == nil {
		strategy = r.strategies[StrategyWeightedRandom]
	}
	if strategy != nil {
		_, ordered := strategy.Select(ctx, candidates)
		return ordered
	}
	primaries, fallbacks := splitPrimariesFallbacks(candidates)
	return append(candidatesToRouteResults(primaries), candidatesToRouteResults(fallbacks)...)
}

// cachedHealthScore returns the health score for (provider, model) from the
// 2s local cache, computing + storing it on miss. Bounds Redis reads (via
// healthFn) to once per 2s per (provider,model) regardless of request rate.
func (r *Resolver) cachedHealthScore(providerName, model string) float64 {
	key := providerName + "|" + model
	if v, ok := r.healthScoreCache.Load(key); ok {
		if ce, ok := v.(*healthScoreCacheEntry); ok && time.Now().Before(ce.expire) {
			return ce.score
		}
	}
	score := r.healthFn(providerName, model)
	r.healthScoreCache.Store(key, &healthScoreCacheEntry{score: score, expire: time.Now().Add(healthScoreCacheTTL)})
	return score
}

// Registry exposes the provider registry (used by background services that
// need to look providers up by name, e.g. batch completion billing).
func (r *Resolver) Registry() *provider.Registry { return r.registry }

func (r *Resolver) Health() *provider.HealthTracker {
	if r == nil {
		return nil
	}
	return r.health
}

// ResolveSingle is a convenience method that returns the first (best) route.
func (r *Resolver) ResolveSingle(ctx context.Context, modelName string, orgID int64) (*RouteResult, error) {
	candidates, err := r.Resolve(ctx, modelName, orgID)
	if err != nil {
		return nil, err
	}
	return candidates[0], nil
}

// tierSufficient returns true if the current tier meets or exceeds the required tier.
func tierSufficient(current, required string) bool {
	tierOrder := map[string]int{
		license.TierCommunity:  0,
		license.TierPro:        1,
		license.TierEnterprise: 2,
	}
	return tierOrder[current] >= tierOrder[required]
}
