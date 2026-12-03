package router

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
)

// Plan-pool expansion (design §7.3). A provider that opts into the plan pool
// (extra_config plan_mode) hosts several upstream accounts in
// provider_accounts, all behind the provider's base_url and adapter. At
// selection time each of its routes is replaced by one route per enabled
// account, ordered for this request; every expanded route carries its own
// shallow copy of the provider row with the account's key in APIKey, so
// callers keep reading route.ProviderRow.APIKey unaware of the pool.

// AccountPoolSource lists the enabled accounts of a provider. Implemented by
// repository.ProviderAccountRepo.
type AccountPoolSource interface {
	ListActive(ctx context.Context, providerID int64) ([]model.ProviderAccount, error)
}

// AccountCooldownReader reports the accounts whose cooldown is still live in
// the store the replicas share (design §8.3). nil = only the in-process
// circuits and each account's persisted cooldown_until are consulted.
type AccountCooldownReader interface {
	CoolingDown(ctx context.Context, accountIDs []int64) (map[int64]time.Time, error)
}

// poolAccount is one enabled account with its key resolved and its configs
// parsed — everything a request needs, prepared once per cache load.
type poolAccount struct {
	id            int64
	name          string
	apiKey        string
	weight        int
	quota         model.AccountQuotaConfig
	cooldownUntil time.Time // zero = none persisted
	headers       *provider.UpstreamHeaderPolicy
}

type accountPool struct {
	accounts []poolAccount
	expire   time.Time
}

// SetAccountPool wires the plan-pool dependencies. Every argument is
// optional: without a source no provider has accounts, and every route stays
// a single-key route. Called once at wiring time, before serving (same
// contract as SetHealthScoreFn).
func (r *Resolver) SetAccountPool(accounts AccountPoolSource, quota *AccountQuotaTracker, cooldowns AccountCooldownReader, affinity *AccountAffinity) {
	r.accounts, r.quota, r.cooldowns, r.affinity = accounts, quota, cooldowns, affinity
	r.accountCache.Range(func(key, _ any) bool {
		r.accountCache.Delete(key)
		return true
	})
}

// expandAccountPool replaces every plan-pool route of an ordered chain with
// its account routes. A provider whose pool cannot be loaded fails the
// resolution: sending its traffic on the provider-level key instead would use
// a credential the admin did not intend for it. A provider with no enabled
// account keeps its route as is — it then serves on its own key, exactly as
// before the pool existed.
func (r *Resolver) expandAccountPool(ctx context.Context, routes []*RouteResult) ([]*RouteResult, error) {
	if r.accounts == nil {
		return routes, nil
	}
	hasPool := false
	for _, rt := range routes {
		if rt.isPoolHost() {
			hasPool = true
			break
		}
	}
	if !hasPool {
		return routes, nil
	}
	out := make([]*RouteResult, 0, len(routes))
	for _, rt := range routes {
		if !rt.isPoolHost() {
			out = append(out, rt)
			continue
		}
		expanded, err := r.expandRoute(ctx, rt)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: load plan pool of provider %s: %v", ErrResolveDegraded, rt.Provider.Name(), err)
		}
		out = append(out, expanded...)
	}
	return out, nil
}

// isPoolHost marks a route that still has to be expanded: the provider opted
// into the pool and the route is not itself an account route.
func (rt *RouteResult) isPoolHost() bool {
	return rt.PlanConfig != nil && rt.PlanConfig.PlanMode && rt.AccountID == 0 && rt.ProviderRow != nil
}

// expandRoute turns one pool-hosting route into one route per account,
// ordered for this request.
func (r *Resolver) expandRoute(ctx context.Context, rt *RouteResult) ([]*RouteResult, error) {
	pool, err := r.accountPool(ctx, rt.ProviderRow)
	if err != nil || len(pool.accounts) == 0 {
		if err != nil {
			return nil, err
		}
		return []*RouteResult{rt}, nil
	}

	pc := rt.PlanConfig
	accounts := pool.accounts
	ids := make([]int64, len(accounts))
	for i, a := range accounts {
		ids[i] = a.id
	}
	// Every dependency is optional: an unwired one reads as "no local
	// knowledge", never as a failure.
	var usages []AccountUsage
	if r.quota != nil {
		usages, _ = r.quota.UsageMany(ctx, ids)
	}
	var cooling map[int64]time.Time
	if r.cooldowns != nil {
		cooling, _ = r.cooldowns.CoolingDown(ctx, ids)
	}
	// A binding only steers when it names an account that is in the pool.
	bound := r.affinity.Lookup(ctx, rt.ProviderRow.ID, AffinityKeyFrom(ctx), pc.AffinityTTL)

	type ranked struct {
		idx      int
		class    AccountAvailability
		score    float64
		affinity bool
	}
	ranks := make([]ranked, len(accounts))
	for i, a := range accounts {
		var usage AccountUsage
		if i < len(usages) {
			usage = usages[i]
		}
		state := provider.CircuitClosed
		if r.health != nil {
			state = r.health.CircuitState(provider.AccountHealthKey(rt.Provider.Name(), a.id), rt.ProviderModel)
		}
		cooldownLive := cooling[a.id].After(time.Now()) || a.cooldownUntil.After(time.Now())
		class := AccountAvailabilityFor(usage, a.quota, state, cooldownLive)
		// Among equally available accounts, the one with the most relative
		// headroom on its tightest window takes the next session.
		minRemaining, _, _ := accountLimits(usage, a.quota)
		rk := ranked{idx: i, class: class, score: float64(a.weight) * minRemaining}
		// The bound account leads while it can still serve, so a running
		// conversation keeps its warm cache; a soft-limited one still counts —
		// it is allowed to spend what is left of its window.
		if a.id == bound && (class == AccountHealthy || class == AccountSoftLimited) {
			rk.affinity = true
		}
		ranks[i] = rk
	}
	sort.SliceStable(ranks, func(i, j int) bool {
		a, b := ranks[i], ranks[j]
		if a.affinity != b.affinity {
			return a.affinity
		}
		if a.class != b.class {
			return a.class < b.class
		}
		return a.score > b.score
	})

	maxSwitches := pc.PoolMaxSwitches
	if maxSwitches <= 0 {
		maxSwitches = len(accounts)
		if maxSwitches > provider.DefaultPoolMaxSwitches {
			maxSwitches = provider.DefaultPoolMaxSwitches
		}
	}
	out := make([]*RouteResult, len(ranks))
	for i, rk := range ranks {
		a := accounts[rk.idx]
		nr := *rt
		row := *rt.ProviderRow
		row.APIKey = a.apiKey
		nr.ProviderRow = &row
		nr.IsPlanPool = true
		nr.AccountID = a.id
		nr.AccountName = a.name
		nr.AccountQuota = a.quota
		nr.AccountState = rk.class
		if rk.idx < len(usages) {
			nr.AccountUsage = usages[rk.idx]
		}
		nr.AffinityHit = rk.affinity
		nr.PoolMaxSwitches = maxSwitches
		nr.UpstreamHeaders = a.headers
		out[i] = &nr
	}
	return out, nil
}

// accountPool returns the provider's enabled accounts, cached for one resolver
// TTL. The load is shared by concurrent callers and published under the M1
// barrier: an invalidation (account added, key rotated, provider switched out
// of plan mode) that lands mid-load makes the result unpublishable, and the
// next request loads again.
func (r *Resolver) accountPool(ctx context.Context, row *model.Provider) (*accountPool, error) {
	now := time.Now()
	if v, ok := r.accountCache.Load(row.ID); ok {
		if p := v.(*accountPool); now.Before(p.expire) {
			return p, nil
		}
		r.accountCache.Delete(row.ID)
	}
	e := r.epoch.Load()
	return r.poolFlights.do(ctx, fmt.Sprintf("%d#%d", row.ID, e), func(lctx context.Context) (*accountPool, error) {
		lctx, cancel := context.WithTimeout(lctx, r.lookupTimeout())
		defer cancel()
		active, err := r.accounts.ListActive(lctx, row.ID)
		if err != nil {
			return nil, err
		}
		p := &accountPool{expire: time.Now().Add(r.ttl)}
		for i := range active {
			if a, ok := r.prepareAccount(lctx, row, &active[i]); ok {
				p.accounts = append(p.accounts, a)
			}
		}
		r.invalidationMu.Lock()
		if r.epoch.Load() == e {
			r.accountCache.Store(row.ID, p)
		}
		r.invalidationMu.Unlock()
		return p, nil
	})
}

// prepareAccount resolves an account's key and parses its configs. An
// account whose key cannot be resolved is left out with a warning: the others
// still serve. A quota config that fails to parse tracks nothing rather than
// parking the account behind limits nobody can read.
func (r *Resolver) prepareAccount(ctx context.Context, row *model.Provider, acct *model.ProviderAccount) (poolAccount, bool) {
	if acct.Status != model.ProviderAccountActive {
		return poolAccount{}, false
	}
	key := acct.APIKey
	var err error
	if r.secretResolver != nil && key != "" {
		key, err = r.secretResolver.Resolve(ctx, key)
	}
	switch {
	case err != nil:
		slog.Warn("plan pool: cannot resolve account key, skipping account", "provider", row.Name, "account", acct.Name, "error", err)
		return poolAccount{}, false
	case key == "":
		slog.Warn("plan pool: account has no key, skipping account", "provider", row.Name, "account", acct.Name)
		return poolAccount{}, false
	}
	quota, qerr := model.ParseAccountQuotaConfig(acct.QuotaConfig)
	if qerr != nil {
		slog.Warn("plan pool: invalid quota_config, tracking no local limits for account", "provider", row.Name, "account", acct.Name, "error", qerr)
		quota = model.AccountQuotaConfig{}.WithDefaults()
	}
	headers, herr := provider.ParseUpstreamHeaderPolicy(row.ExtraConfig, acct.ExtraHeaders)
	if herr != nil {
		slog.Warn("plan pool: invalid header policy, sending default headers for account", "provider", row.Name, "account", acct.Name, "error", herr)
		headers = nil
	}
	a := poolAccount{
		id: acct.ID, name: acct.Name, apiKey: key, weight: acct.Weight,
		quota: quota, headers: headers,
	}
	if acct.CooldownUntil != nil {
		a.cooldownUntil = *acct.CooldownUntil
	}
	return a, true
}

func (r *Resolver) lookupTimeout() time.Duration {
	if lt := r.resolveTimeout.Load(); lt > 0 {
		return time.Duration(lt)
	}
	return 2 * time.Second
}
