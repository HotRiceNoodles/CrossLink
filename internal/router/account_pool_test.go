package router

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/secret"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

type fakePoolSource struct {
	accounts []model.ProviderAccount
	err      error
	calls    atomic.Int32
}

func (f *fakePoolSource) ListActive(context.Context, int64) ([]model.ProviderAccount, error) {
	f.calls.Add(1)
	return f.accounts, f.err
}

type fakeCooldowns struct{ cooling map[int64]time.Time }

func (f fakeCooldowns) CoolingDown(context.Context, []int64) (map[int64]time.Time, error) {
	return f.cooling, nil
}

const poolProviderExtra = `{"plan_mode":true,"affinity_ttl_seconds":120,"user_agent_mode":"override","user_agent_value":"pool-agent/1.0","upstream_headers":{"X-Client-Source":"crosslink","X-Tier":"shared"}}`

func poolProvider(extra string) model.Provider {
	return model.Provider{ID: 11, Name: "pool", Status: 1, APIKey: "provider-key", ExtraConfig: datatypes.JSON(extra)}
}

func poolMapping(id int64, name, upstream string, weight int, p model.Provider, extra string) model.ProviderModel {
	return model.ProviderModel{
		ID: id, ProviderID: p.ID, ModelName: name, ProviderModel: upstream, Weight: weight, Priority: 1,
		Status: 1, RoutingStrategy: "weighted_random", Provider: p, ExtraConfig: datatypes.JSON(extra),
	}
}

// newPoolResolver wires a resolver over the given mappings with the plan-pool
// dependencies. The registry holds "pool" and "overflow".
func newPoolResolver(t *testing.T, repo ProviderModelRepo, pool AccountPoolSource, quota *AccountQuotaTracker, affinity *AccountAffinity, cooldowns AccountCooldownReader) *Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("pool", &mockProvider{name: "pool"})
	reg.Register("overflow", &mockProvider{name: "overflow"})
	r := NewResolver(reg, repo, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, nil)
	r.SetAccountPool(pool, quota, cooldowns, affinity)
	return r
}

func accountIDs(routes []*RouteResult) []int64 {
	out := make([]int64, len(routes))
	for i, rt := range routes {
		out[i] = rt.AccountID
	}
	return out
}

func TestResolver_ExpandsPlanPoolIntoAccountRoutes(t *testing.T) {
	pool := poolProvider(poolProviderExtra)
	overflow := model.Provider{ID: 12, Name: "overflow", Status: 1, APIKey: "overflow-key"}
	rows := map[string][]model.ProviderModel{"glm-5": {
		poolMapping(1, "glm-5", "glm-5", 10, pool, ""),
		poolMapping(2, "glm-5", "glm-5-upstream", 0, overflow, ""),
	}}
	soon := time.Now().Add(time.Hour)
	src := &fakePoolSource{accounts: []model.ProviderAccount{
		{ID: 101, Name: "gold", APIKey: "k-gold", Weight: 100, Status: 1, ExtraHeaders: datatypes.JSON(`{"X-Tier":"gold"}`)},
		{ID: 102, Name: "plain", APIKey: "k-plain", Weight: 100, Status: 1, ExtraHeaders: datatypes.JSON(`{}`)},
		{ID: 103, Name: "off", APIKey: "k-off", Weight: 100, Status: model.ProviderAccountDisabled, CooldownUntil: &soon},
	}}
	r := newPoolResolver(t, &mockProviderModelRepo{data: rows}, src, NewAccountQuotaTracker(nil), NewAccountAffinity(nil), nil)

	// Once through the DB path, once through the cache-hit path: both expand.
	for round := 0; round < 2; round++ {
		routes, err := r.Resolve(context.Background(), "glm-5", 0)
		require.NoError(t, err)
		require.Len(t, routes, 3, "two enabled accounts + the overflow provider")
		assert.Equal(t, []int64{101, 102, 0}, accountIDs(routes))
		assert.Equal(t, "pool", routes[0].Provider.Name())
		assert.Equal(t, "overflow", routes[2].Provider.Name(), "the provider order of the chain is kept")
		assert.False(t, routes[2].IsPlanPool, "a provider outside the pool is untouched")

		gold, plain := routes[0], routes[1]
		assert.True(t, gold.IsPlanPool && plain.IsPlanPool)
		assert.Equal(t, "gold", gold.AccountName)
		assert.Equal(t, "k-gold", gold.ProviderRow.APIKey)
		assert.Equal(t, "k-plain", plain.ProviderRow.APIKey)
		assert.NotSame(t, gold.ProviderRow, plain.ProviderRow, "each route owns its provider row copy")
		assert.Equal(t, "pool#acc:101", gold.HealthKey())
		assert.Equal(t, "pool#acc:102|glm-5", provider.AccountHealthKey("pool", 102)+"|glm-5", "the model-scoped circuit key")
		assert.Equal(t, "overflow", routes[2].HealthKey())
		assert.Equal(t, 2, gold.PoolMaxSwitches, "min(enabled accounts, default cap)")
		assert.Equal(t, AccountHealthy, gold.AccountState)
		assert.False(t, gold.AffinityHit)
		require.NotNil(t, gold.PlanConfig)
		assert.Equal(t, 2*time.Minute, gold.PlanConfig.AffinityTTL)
		assert.Equal(t, 10, gold.Weight, "the mapping's weight carries over to every account route")

		// Header policy: provider defaults, account overrides by name.
		require.NotNil(t, gold.UpstreamHeaders)
		assert.Equal(t, provider.UserAgentOverride, gold.UpstreamHeaders.UserAgentMode)
		assert.Equal(t, "pool-agent/1.0", gold.UpstreamHeaders.UserAgentValue)
		assert.Equal(t, map[string]string{"X-Client-Source": "crosslink", "X-Tier": "gold"}, gold.UpstreamHeaders.ExtraHeaders)
		assert.Equal(t, map[string]string{"X-Client-Source": "crosslink", "X-Tier": "shared"}, plain.UpstreamHeaders.ExtraHeaders)
	}
	assert.EqualValues(t, 1, src.calls.Load(), "the pool is loaded once and cached")
}

func TestResolver_AccountOrdering(t *testing.T) {
	pool := poolProvider(poolProviderExtra)
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, pool, "")}}
	soon := time.Now().Add(time.Hour)
	quotaCfg := func(limit int64) datatypes.JSON {
		return datatypes.JSON(fmt.Sprintf(`{"limit_5h_requests":%d}`, limit))
	}
	src := &fakePoolSource{accounts: []model.ProviderAccount{
		{ID: 101, Name: "a", APIKey: "a", Weight: 100, Status: 1},                            // circuit open
		{ID: 102, Name: "b", APIKey: "b", Weight: 100, Status: 1, QuotaConfig: quotaCfg(10)}, // hard limited
		{ID: 103, Name: "c", APIKey: "c", Weight: 100, Status: 1, QuotaConfig: quotaCfg(10)}, // soft limited
		{ID: 104, Name: "d", APIKey: "d", Weight: 100, Status: 1},                            // healthy
		{ID: 105, Name: "e", APIKey: "e", Weight: 50, Status: 1},                             // healthy, lighter
		{ID: 106, Name: "f", APIKey: "f", Weight: 100, Status: 1},                            // healthy, bound to the session
		{ID: 107, Name: "g", APIKey: "g", Weight: 100, Status: 1, CooldownUntil: &soon},      // persisted cooldown
		{ID: 109, Name: "i", APIKey: "i", Weight: 100, Status: 1},                            // cooling in the shared store
		{ID: 108, Name: "h", APIKey: "h", Weight: 100, Status: model.ProviderAccountDisabled},
	}}
	reg := provider.NewRegistry()
	reg.Register("pool", &mockProvider{name: "pool"})
	health := provider.NewHealthTracker()
	r := NewResolver(reg, &mockProviderModelRepo{data: rows}, health,
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, nil)
	quota := NewAccountQuotaTracker(nil)
	affinity := NewAccountAffinity(nil)
	r.SetAccountPool(src, quota, fakeCooldowns{cooling: map[int64]time.Time{109: soon}}, affinity)

	ctx := context.Background()
	health.RecordPersistentFailure("pool#acc:101", "", "account", time.Minute)
	require.NoError(t, quota.Record(ctx, 102, 10, 0))
	require.NoError(t, quota.Record(ctx, 103, 9, 0))
	sess := AffinityKey("pck", "sess")
	require.NoError(t, affinity.Bind(ctx, pool.ID, sess, 106, time.Minute))

	routes, err := r.Resolve(ContextWithAffinity(ctx, sess), "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 8, "the disabled account is out; every other account keeps a route")
	assert.Equal(t, []int64{106, 104, 105, 103, 101, 107, 109, 102}, accountIDs(routes),
		"bound → healthy by weight×headroom → soft-limited → cooling (circuit, persisted, shared) → hard-limited")
	assert.Equal(t, []AccountAvailability{
		AccountHealthy, AccountHealthy, AccountHealthy, AccountSoftLimited,
		AccountCooledDown, AccountCooledDown, AccountCooledDown, AccountHardLimited,
	}, []AccountAvailability{routes[0].AccountState, routes[1].AccountState, routes[2].AccountState, routes[3].AccountState, routes[4].AccountState, routes[5].AccountState, routes[6].AccountState, routes[7].AccountState})
	assert.True(t, routes[0].AffinityHit)
	for _, rt := range routes[1:] {
		assert.False(t, rt.AffinityHit)
	}

	// Without a session binding the same chain is ordered on standing alone.
	routes, err = r.Resolve(ctx, "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{104, 106, 105, 103, 101, 107, 109, 102}, accountIDs(routes))

	// A bound account that may still serve leads even when soft limited...
	require.NoError(t, affinity.Bind(ctx, pool.ID, sess, 103, time.Minute))
	routes, err = r.Resolve(ContextWithAffinity(ctx, sess), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(103), routes[0].AccountID)
	assert.True(t, routes[0].AffinityHit)

	// ...but a binding to an exhausted or cooling account does not steer.
	for _, dead := range []int64{102, 101, 107, 109} {
		require.NoError(t, affinity.Bind(ctx, pool.ID, sess, dead, time.Minute))
		routes, err = r.Resolve(ContextWithAffinity(ctx, sess), "glm-5", 0)
		require.NoError(t, err)
		assert.Equal(t, int64(104), routes[0].AccountID, "bound to %d", dead)
		assert.False(t, routes[0].AffinityHit)
	}

	// A binding to an account that is no longer in the pool is ignored.
	require.NoError(t, affinity.Bind(ctx, pool.ID, sess, 555, time.Minute))
	routes, err = r.Resolve(ContextWithAffinity(ctx, sess), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(104), routes[0].AccountID)
}

func TestResolver_PoolWithoutAccountsServesOnProviderKey(t *testing.T) {
	pool := poolProvider(poolProviderExtra)
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, pool, "")}}
	src := &fakePoolSource{}
	r := newPoolResolver(t, &mockProviderModelRepo{data: rows}, src, nil, nil, nil)

	routes, err := r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.False(t, routes[0].IsPlanPool)
	assert.Equal(t, int64(0), routes[0].AccountID)
	assert.Equal(t, "provider-key", routes[0].ProviderRow.APIKey, "no pool: the provider behaves exactly as before")
	assert.Equal(t, "pool", routes[0].HealthKey())
}

func TestResolver_PoolLoadFailureIsDegraded(t *testing.T) {
	pool := poolProvider(poolProviderExtra)
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, pool, "")}}
	src := &fakePoolSource{err: errors.New("dial tcp: connection refused"), accounts: []model.ProviderAccount{{ID: 101, APIKey: "k"}}}
	r := newPoolResolver(t, &mockProviderModelRepo{data: rows}, src, nil, nil, nil)

	_, err := r.Resolve(context.Background(), "glm-5", 0)
	require.ErrorIs(t, err, ErrResolveDegraded)
	assert.Contains(t, err.Error(), "load plan pool of provider pool",
		"an unreadable pool fails the request instead of sending it on the provider-level key")

	// A caller that hung up is not a degradation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = r.Resolve(ctx, "glm-5", 0)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResolver_NonPlanProviderIsNeverExpanded(t *testing.T) {
	plain := model.Provider{ID: 13, Name: "pool", Status: 1, APIKey: "provider-key", ExtraConfig: datatypes.JSON(`{"wildcard_enabled":true}`)}
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, plain, "")}}
	src := &fakePoolSource{err: errors.New("must not be consulted"), accounts: []model.ProviderAccount{{ID: 101, APIKey: "k", Status: 1}}}
	r := newPoolResolver(t, &mockProviderModelRepo{data: rows}, src, nil, nil, nil)

	routes, err := r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.False(t, routes[0].IsPlanPool)
	assert.Equal(t, "provider-key", routes[0].ProviderRow.APIKey)
	assert.EqualValues(t, 0, src.calls.Load(), "the accounts table is only read for providers that opted into the pool")
}

func TestResolver_PoolCacheInvalidationAndUnusableAccounts(t *testing.T) {
	pool := poolProvider(poolProviderExtra)
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, pool, "")}}
	t.Setenv("CROSSLINK_TEST_POOL_KEY", "from-env")
	src := &fakePoolSource{accounts: []model.ProviderAccount{
		{ID: 101, Name: "env", APIKey: "env://CROSSLINK_TEST_POOL_KEY", Weight: 100, Status: 1},
		{ID: 102, Name: "missing", APIKey: "env://CROSSLINK_TEST_POOL_KEY_MISSING", Weight: 100, Status: 1},
		{ID: 103, Name: "empty", APIKey: "", Weight: 100, Status: 1},
		{ID: 104, Name: "bad-quota", APIKey: "k", Weight: 100, Status: 1, QuotaConfig: datatypes.JSON(`{"limit_5h_requests":-5}`)},
		{ID: 105, Name: "bad-headers", APIKey: "k", Weight: 100, Status: 1, ExtraHeaders: datatypes.JSON(`{"X-Tier":7}`)},
	}}
	resolver := secret.NewSecretResolver(time.Minute)
	resolver.Register(secret.NewEnvSecretStore())
	reg := provider.NewRegistry()
	reg.Register("pool", &mockProvider{name: "pool"})
	r := NewResolver(reg, &mockProviderModelRepo{data: rows}, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, resolver, nil)
	r.SetAccountPool(src, nil, nil, nil)

	routes, err := r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	ids := accountIDs(routes)
	assert.ElementsMatch(t, []int64{101, 104, 105}, ids, "unresolvable and empty keys drop out; the rest of the pool serves")
	byID := map[int64]*RouteResult{}
	for _, rt := range routes {
		byID[rt.AccountID] = rt
	}
	assert.Equal(t, "from-env", byID[101].ProviderRow.APIKey, "env:// references resolve like the provider key does")
	assert.False(t, byID[104].AccountQuota.Configured(), "an unreadable quota_config tracks nothing")
	assert.InDelta(t, model.DefaultSoftThreshold, byID[104].AccountQuota.SoftThreshold, 1e-9)
	assert.Nil(t, byID[105].UpstreamHeaders, "an undecodable header policy sends the default headers rather than half a policy")

	// A new account becomes visible on the next request after an
	// invalidation, not a TTL later.
	src.accounts = append(src.accounts, model.ProviderAccount{ID: 106, Name: "late", APIKey: "k", Weight: 100, Status: 1})
	routes, err = r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	assert.NotContains(t, accountIDs(routes), int64(106), "still served from the pool cache")
	r.Invalidate()
	routes, err = r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	assert.Contains(t, accountIDs(routes), int64(106))
}

func TestRouteResult_HealthKeyAndHeaderPlumbing(t *testing.T) {
	plain := &RouteResult{Provider: &mockProvider{name: "p"}}
	assert.Equal(t, "p", plain.HealthKey())
	ctx := context.WithValue(context.Background(), routeResultCtxKey{}, true)
	assert.Same(t, ctx, plain.ApplyUpstreamHeaders(ctx), "no policy: the context is returned as is")
	policy := &provider.UpstreamHeaderPolicy{UserAgentMode: provider.UserAgentOverride, UserAgentValue: "x/1"}
	withPolicy := &RouteResult{Provider: &mockProvider{name: "p"}, UpstreamHeaders: policy}
	assert.NotSame(t, ctx, withPolicy.ApplyUpstreamHeaders(ctx), "with a policy a derived context is returned")

	// HealthTracker keys: the account key, and the account|model circuit the
	// tracker derives from it (Snapshot reports the account part as the
	// provider name).
	key, id, ok := provider.ParseAccountHealthKey("pool#acc:42")
	assert.True(t, ok)
	assert.Equal(t, "pool", key)
	assert.Equal(t, int64(42), id)
	key, id, ok = provider.ParseAccountHealthKey("pool#acc:42|glm-5")
	assert.True(t, ok)
	assert.Equal(t, "pool", key)
	assert.Equal(t, int64(42), id)
	_, _, ok = provider.ParseAccountHealthKey("pool")
	assert.False(t, ok)
	_, _, ok = provider.ParseAccountHealthKey("pool#acc:x")
	assert.False(t, ok)
}

type routeResultCtxKey struct{}
