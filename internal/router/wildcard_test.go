package router

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// wildcardRepoFake is a mapping repo with the optional wildcard extension,
// counting each kind of lookup.
type wildcardRepoFake struct {
	mockProviderModelRepo
	wildcard     []model.ProviderModel
	exactCalls   atomic.Int32
	wildcardCall atomic.Int32
	wildcardErr  error
}

func (f *wildcardRepoFake) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	f.exactCalls.Add(1)
	return f.data[name], nil
}

func (f *wildcardRepoFake) FindWildcardMappings(context.Context, int64) ([]model.ProviderModel, error) {
	f.wildcardCall.Add(1)
	return f.wildcard, f.wildcardErr
}

func planProvider(id int64, name, extra string) model.Provider {
	return model.Provider{ID: id, Name: name, Status: 1, APIKey: "k-" + name, ExtraConfig: datatypes.JSON(extra)}
}

func newWildcardResolver(t *testing.T, repo ProviderModelRepo, names ...string) *Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	for _, n := range names {
		reg.Register(n, &mockProvider{name: n})
	}
	return NewResolver(reg, repo, nil, map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, nil)
}

const wildcardOn = `{"plan_mode":true,"wildcard_enabled":true}`

func TestResolver_WildcardPassthroughForwardsTheRequestedName(t *testing.T) {
	pool := planProvider(1, "pool", wildcardOn)
	repo := &wildcardRepoFake{wildcard: []model.ProviderModel{
		poolMapping(1, "*", "*", 100, pool, `{"allowed_extensions":["prompt_cache_key"],"num_retries":2}`),
	}}
	r := newWildcardResolver(t, repo, "pool")

	for i := 0; i < 3; i++ {
		routes, err := r.Resolve(context.Background(), "brand-new-model", 0)
		require.NoError(t, err)
		require.Len(t, routes, 1)
		assert.Equal(t, "brand-new-model", routes[0].ProviderModel, "the client's model name goes upstream as is")
		assert.Equal(t, "pool", routes[0].Provider.Name())
		assert.Equal(t, 100, routes[0].Weight, "on its own a wildcard rule is a primary")
		assert.Equal(t, []string{"prompt_cache_key"}, routes[0].AllowedExtensions, "the wildcard row's own extra_config applies")
		assert.Equal(t, 2, routes[0].RetryConfig.NumRetries)
		assert.False(t, routes[0].IsPlanPool, "a plan provider without accounts stays a plain route")
	}

	// The lookups are amortized: one exact query (the negative cache remembers
	// the miss) and one wildcard query (the rules cache) for all three.
	assert.EqualValues(t, 1, repo.exactCalls.Load())
	assert.EqualValues(t, 1, repo.wildcardCall.Load())
	_, cached := r.cache.Load("brand-new-model:0")
	assert.False(t, cached, "a wildcard-only model is never cached under its own name")

	// A name never seen before needs one exact lookup of its own; the
	// wildcard rules are not queried again.
	_, err := r.Resolve(context.Background(), "another-new-model", 0)
	require.NoError(t, err)
	assert.EqualValues(t, 2, repo.exactCalls.Load())
	assert.EqualValues(t, 1, repo.wildcardCall.Load())
}

func TestResolver_WildcardExplicitTargetIsKept(t *testing.T) {
	pool := planProvider(1, "pool", wildcardOn)
	repo := &wildcardRepoFake{wildcard: []model.ProviderModel{poolMapping(1, "*", "fixed-upstream-model", 100, pool, "")}}
	r := newWildcardResolver(t, repo, "pool")

	routes, err := r.Resolve(context.Background(), "anything", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, "fixed-upstream-model", routes[0].ProviderModel, "a wildcard row that names a concrete target keeps it")
}

func TestResolver_WildcardMostSpecificPatternWinsOncePerProvider(t *testing.T) {
	pool := planProvider(1, "pool", wildcardOn)
	repo := &wildcardRepoFake{wildcard: []model.ProviderModel{
		poolMapping(1, "*", "*", 100, pool, `{"num_retries":1}`),         // InputPrice 0.1
		poolMapping(2, "glm-*", "glm-*", 100, pool, `{"num_retries":3}`), // InputPrice 0.5
	}}
	repo.wildcard[0].InputPrice, repo.wildcard[1].InputPrice = 0.1, 0.5
	r := newWildcardResolver(t, repo, "pool")

	routes, err := r.Resolve(context.Background(), "glm-x", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1, "one provider serves a model once")
	assert.InDelta(t, 0.5, routes[0].InputPrice, 1e-9, "glm-* beats * on the same provider")
	assert.Equal(t, "glm-x", routes[0].ProviderModel)

	routes, err = r.Resolve(context.Background(), "qwen-x", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.InDelta(t, 0.1, routes[0].InputPrice, 1e-9, "the global rule serves the rest")
}

func TestResolver_ExactMappingOwnsItsModel(t *testing.T) {
	exact := planProvider(1, "exact", "")
	pool := planProvider(2, "pool", wildcardOn)
	same := planProvider(3, "same", wildcardOn)
	repo := &wildcardRepoFake{
		mockProviderModelRepo: mockProviderModelRepo{data: map[string][]model.ProviderModel{
			"glm-5": {
				poolMapping(10, "glm-5", "glm-5-exact", 5, exact, ""),
				poolMapping(11, "glm-5", "glm-5-same", 7, same, ""),
			},
			"other": {poolMapping(12, "other", "other", 3, exact, "")},
		}},
		wildcard: []model.ProviderModel{
			poolMapping(1, "*", "*", 100, pool, ""),
			poolMapping(2, "*", "*", 100, same, ""),
		},
	}
	r := newWildcardResolver(t, repo, "exact", "pool", "same")

	// "glm-5" has exact mappings: they stay primaries (their weight, their
	// price), the pool's wildcard rule is a fallback behind them, and the
	// provider that already has an exact mapping is not repeated.
	routes, err := r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 3)
	assert.ElementsMatch(t, []string{"glm-5-exact", "glm-5-same"}, []string{routes[0].ProviderModel, routes[1].ProviderModel})
	assert.Equal(t, "pool", routes[2].Provider.Name())
	assert.Equal(t, 0, routes[2].Weight, "behind an exact mapping the wildcard rule is a fallback")
	assert.Equal(t, "glm-5", routes[2].ProviderModel)

	// An exactly-mapped model whose provider has no exact mapping of its own
	// still picks up every wildcard provider as a fallback.
	routes, err = r.Resolve(context.Background(), "other", 0)
	require.NoError(t, err)
	require.Len(t, routes, 3)
	assert.Equal(t, "exact", routes[0].Provider.Name())
	assert.Equal(t, 3, routes[0].Weight, "untouched primary")
	assert.ElementsMatch(t, []string{"pool", "same"}, []string{routes[1].Provider.Name(), routes[2].Provider.Name()})
	assert.Equal(t, "other", routes[1].ProviderModel)
	assert.Zero(t, routes[1].Weight)
	assert.Zero(t, routes[2].Weight)

	// A model with an exact mapping IS cached under its name (the name is the
	// admin's, not the client's), wildcard fallback included.
	_, cached := r.cache.Load("other:0")
	assert.True(t, cached)
}

func TestResolver_WildcardAllowlistNarrowsTheRule(t *testing.T) {
	pool := planProvider(1, "pool", `{"plan_mode":true,"wildcard_enabled":true,"wildcard_allowlist":["glm-*","qwen3-coder-plus"]}`)
	repo := &wildcardRepoFake{wildcard: []model.ProviderModel{poolMapping(1, "*", "*", 100, pool, "")}}
	r := newWildcardResolver(t, repo, "pool")

	for _, ok := range []string{"glm-5", "qwen3-coder-plus"} {
		_, err := r.Resolve(context.Background(), ok, 0)
		require.NoError(t, err, ok)
	}
	for _, no := range []string{"qwen3-coder-flash", "gpt-5", "my-glm-5"} {
		_, err := r.Resolve(context.Background(), no, 0)
		require.Error(t, err, no)
		assert.Contains(t, err.Error(), "no provider found")
	}
}

func TestResolver_WildcardNeedsThePlanPoolOptIn(t *testing.T) {
	notPlan := planProvider(1, "notplan", `{"wildcard_enabled":true}`)
	notEnabled := planProvider(2, "off", `{"plan_mode":true}`)
	repo := &wildcardRepoFake{wildcard: []model.ProviderModel{
		poolMapping(1, "*", "*", 100, notPlan, ""),
		poolMapping(2, "*", "*", 100, notEnabled, ""),
	}}
	r := newWildcardResolver(t, repo, "notplan", "off")

	_, err := r.Resolve(context.Background(), "anything", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no provider found", "a '*' row only comes alive on a plan pool provider with passthrough on")
}

func TestResolver_WildcardNegativeCacheYieldsToInvalidation(t *testing.T) {
	pool := planProvider(1, "pool", wildcardOn)
	repo := &wildcardRepoFake{
		mockProviderModelRepo: mockProviderModelRepo{data: map[string][]model.ProviderModel{}},
		wildcard:              []model.ProviderModel{poolMapping(1, "*", "*", 100, pool, `{"num_retries":4}`)},
	}
	r := newWildcardResolver(t, repo, "pool")

	routes, err := r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, 4, routes[0].RetryConfig.NumRetries, "served by the wildcard rule")

	// An exact mapping appears in the DB, but within the TTL the negative
	// cache still answers "no exact mapping" ...
	repo.data["m"] = []model.ProviderModel{poolMapping(9, "m", "m-exact", 100, pool, `{"num_retries":9}`)}
	routes, err = r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err)
	assert.Equal(t, 4, routes[0].RetryConfig.NumRetries)

	// ... until the model-targeted invalidation the admin path issues.
	r.InvalidateModel("m")
	routes, err = r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err)
	assert.Equal(t, 9, routes[0].RetryConfig.NumRetries)
	assert.EqualValues(t, 2, repo.exactCalls.Load())

	// A full invalidation also reloads the wildcard rules.
	repo.wildcard = nil
	r.Invalidate()
	_, err = r.Resolve(context.Background(), "never-seen", 0)
	require.Error(t, err)
	assert.EqualValues(t, 2, repo.wildcardCall.Load())
}

func TestResolver_RepoWithoutWildcardSupport(t *testing.T) {
	// The existing fake implements only ProviderModelRepo: nothing changes.
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{}}
	r := newWildcardResolver(t, repo, "pool")
	_, err := r.Resolve(context.Background(), "m", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no provider found")
}

func TestResolver_WildcardLookupFailureIsDegraded(t *testing.T) {
	repo := &wildcardRepoFake{wildcardErr: errors.New("dial tcp: connection refused")}
	r := newWildcardResolver(t, repo, "pool")

	_, err := r.Resolve(context.Background(), "m", 0)
	require.ErrorIs(t, err, ErrResolveDegraded)
	assert.Contains(t, err.Error(), "wildcard")
}

// TestResolver_WildcardRandomNamesKeepTheCachesBounded is the stress check of
// the verification plan: the names wildcard clients ask for are theirs to
// invent, so nothing may grow with them. The route cache never holds a
// wildcard-only plan, the negative cache that spares the exact lookup is
// capped, and the rules are loaded once.
func TestResolver_WildcardRandomNamesKeepTheCachesBounded(t *testing.T) {
	pool := planProvider(1, "pool", wildcardOn)
	repo := &wildcardRepoFake{wildcard: []model.ProviderModel{poolMapping(1, "glm-*", "glm-*", 100, pool, "")}}
	r := newWildcardResolver(t, repo, "pool")
	// The loop below is 4×exactMissCap resolves; on a loaded machine that
	// outlasts the default 30s resolver TTL, and the cache legitimately
	// expiring mid-loop reloads the rules — a second load that is correct
	// behavior, not a leak. The count under test is "the cache serves every
	// name", so give it a TTL no plausible run can reach.
	r.ttl = time.Hour
	rng := rand.New(rand.NewSource(1))

	names := 4 * exactMissCap
	for i := 0; i < names; i++ {
		name := fmt.Sprintf("glm-%d-%d", i, rng.Int63())
		routes, err := r.Resolve(context.Background(), name, 0)
		require.NoError(t, err)
		require.Len(t, routes, 1, name)
		assert.Equal(t, name, routes[0].ProviderModel, "forwarded as asked")
	}

	cachedRoutes := 0
	r.cache.Range(func(_, _ any) bool { cachedRoutes++; return true })
	assert.Zero(t, cachedRoutes, "a wildcard-only plan is never cached under the client's name")
	r.exactMissMu.Lock()
	misses := len(r.exactMiss)
	r.exactMissMu.Unlock()
	assert.LessOrEqual(t, misses, exactMissCap, "the negative cache stays within its cap")
	assert.EqualValues(t, 1, repo.wildcardCall.Load(), "the rules were loaded once for every name")
}

func TestWildcardTargets(t *testing.T) {
	allow := func(extra string) *provider.PlanConfig { return provider.ParsePlanConfig([]byte(extra)) }
	rule := func(id, providerID int64, pattern string, pc *provider.PlanConfig) wildcardRule {
		return wildcardRule{m: model.ProviderModel{ID: id, ModelName: pattern, ProviderID: providerID, Weight: 100}, pc: pc}
	}
	rules := []wildcardRule{
		rule(1, 1, "*", allow(wildcardOn)),
		rule(2, 20, "glm-*", allow(wildcardOn)),    // one provider with three rules of
		rule(3, 20, "glm-4*", allow(wildcardOn)),   // increasing specificity ...
		rule(4, 20, "glm-4.6*", allow(wildcardOn)), // ... so only its best may serve
		rule(5, 5, "*", allow(`{"plan_mode":true,"wildcard_enabled":true,"wildcard_allowlist":["kimi-*"]}`)),
		rule(6, 6, "*", allow(`{"plan_mode":true,"wildcard_enabled":true,"wildcard_allowlist":["glm-4.6"]}`)),
		rule(7, 7, "*", allow(`{"plan_mode":true}`)),
		rule(8, 8, "gl*m", allow(wildcardOn)),
	}

	hits := wildcardTargets(rules, "glm-4.6")
	ids := make([]int64, len(hits))
	for i, h := range hits {
		ids[i] = h.m.ID
	}
	assert.Equal(t, []int64{4, 1, 6}, ids,
		"longest prefix first; one rule per provider; the allowlist decides; passthrough off = no rule; an interior star is a literal")

	assert.Empty(t, wildcardTargets(nil, "x"))

	hits = wildcardTargets(rules, "kimi-k2.5")
	require.Len(t, hits, 2)
	assert.Equal(t, []int64{1, 5}, []int64{hits[0].m.ID, hits[1].m.ID},
		"the narrow allowlist does not change pattern order: both are the global pattern, weight order holds")

	fromWildcard := map[int64]bool{}
	exact := []model.ProviderModel{{ID: 50, ProviderID: 9}, {ID: 51, ProviderID: 1}}
	merged := mergeWildcard(exact, hits, fromWildcard)
	var mergedIDs []int64
	for _, m := range merged {
		mergedIDs = append(mergedIDs, m.ID)
	}
	assert.Equal(t, []int64{50, 51, 5}, mergedIDs,
		"exact rows lead; a provider already present exactly is not repeated")
	assert.Equal(t, map[int64]bool{5: true}, fromWildcard)

	// Without exact rows the wildcard targets are the whole list, in order.
	fromWildcard = map[int64]bool{}
	assert.Len(t, mergeWildcard(nil, hits, fromWildcard), 2)
	assert.Len(t, fromWildcard, 2)
}
