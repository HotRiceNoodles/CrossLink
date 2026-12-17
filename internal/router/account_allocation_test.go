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
)

// Directed allocations (migration 000140): who may use a pool account, and
// how much of it per month.

type fakeAllocSource struct {
	allocs []model.ProviderAccountAllocation
	err    error
	calls  atomic.Int32
}

func (f *fakeAllocSource) ListByAccounts(context.Context, []int64) ([]model.ProviderAccountAllocation, error) {
	f.calls.Add(1)
	return f.allocs, f.err
}

func sharedAccount(id int64, weight int) model.ProviderAccount {
	return model.ProviderAccount{ID: id, Name: fmt.Sprintf("acc-%d", id), APIKey: "k", Weight: weight, Status: 1}
}

func reservedAccount(id int64, weight int) model.ProviderAccount {
	a := sharedAccount(id, weight)
	a.Name, a.Reserved = "reserved", true
	return a
}

func orgAllocation(id, accountID, orgID int64) model.ProviderAccountAllocation {
	return model.ProviderAccountAllocation{ID: id, AccountID: accountID, Scope: model.AllocationScopeOrg, TargetID: orgID}
}

func scopedCaller(orgID, teamID, projectID int64) context.Context {
	return ContextWithCallerScope(context.Background(), model.CallerScope{OrgID: orgID, TeamID: teamID, ProjectID: projectID})
}

// newAllocResolver wires a one-model chain whose only provider is a plan pool
// with the given accounts, allocations and allocation tracker.
func newAllocResolver(t *testing.T, src *fakePoolSource, allocs AccountAllocationSource, usage *AccountAllocationTracker) *Resolver {
	t.Helper()
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, poolProvider(poolProviderExtra), "")}}
	r := newPoolResolver(t, &mockProviderModelRepo{data: rows}, src, nil, nil, nil)
	r.SetAccountAllocations(allocs, usage)
	return r
}

func TestResolver_ReservedAccountServesOnlyItsAllocatedCallers(t *testing.T) {
	src := &fakePoolSource{accounts: []model.ProviderAccount{sharedAccount(101, 100), reservedAccount(102, 100)}}
	allocs := &fakeAllocSource{allocs: []model.ProviderAccountAllocation{orgAllocation(1, 102, 7)}}
	r := newAllocResolver(t, src, allocs, nil)

	routes, err := r.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{102, 101}, accountIDs(routes), "the caller's directed account leads, the shared one follows")
	require.NotNil(t, routes[0].Allocation)
	assert.EqualValues(t, 1, routes[0].Allocation.ID)
	assert.Nil(t, routes[1].Allocation, "the shared account is not served under an allocation")

	for name, ctx := range map[string]context.Context{
		"another org": scopedCaller(8, 0, 0),
		"no owner":    context.Background(),
	} {
		routes, err = r.Resolve(ctx, "glm-5", 0)
		require.NoError(t, err, name)
		assert.Equal(t, []int64{101}, accountIDs(routes), "%s: a reserved account is invisible", name)
	}

	// A pool made only of reserved accounts leaves such a caller no route at all.
	src.accounts = []model.ProviderAccount{reservedAccount(102, 100)}
	r.Invalidate()
	routes, err = r.Resolve(scopedCaller(8, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Empty(t, routes)
	routes, err = r.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{102}, accountIDs(routes))
}

func TestResolver_SpentAllocationLosesTheAccountNotTheRequest(t *testing.T) {
	src := &fakePoolSource{accounts: []model.ProviderAccount{sharedAccount(101, 100), reservedAccount(102, 100)}}
	requestCapped := orgAllocation(1, 102, 7)
	requestCapped.LimitMonthlyRequests = 2
	tokenCapped := model.ProviderAccountAllocation{ID: 2, AccountID: 101, Scope: model.AllocationScopeOrg, TargetID: 7}
	tokenCapped.LimitMonthlyTokens = 1000
	allocs := &fakeAllocSource{allocs: []model.ProviderAccountAllocation{requestCapped, tokenCapped}}
	tracker := NewAccountAllocationTracker(nil)
	r := newAllocResolver(t, src, allocs, tracker)
	ctx := scopedCaller(7, 0, 0)

	routes, err := r.Resolve(ctx, "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 2)
	assert.Equal(t, []int64{101, 102}, accountIDs(routes), "both accounts are allocated: weight decides between equals")

	// The token cap on 101 is hit: 101 drops out for this caller, 102 remains.
	require.NoError(t, tracker.Record(ctx, AllocationKey{AccountID: 101, Scope: model.AllocationScopeOrg, TargetID: 7}, 1, 1000))
	routes, err = r.Resolve(ctx, "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{102}, accountIDs(routes))

	// The request cap on 102 is hit too: the caller is back on the shared pool
	// only, with no account of its own.
	require.NoError(t, tracker.Record(ctx, AllocationKey{AccountID: 102, Scope: model.AllocationScopeOrg, TargetID: 7}, 2, 0))
	routes, err = r.Resolve(ctx, "glm-5", 0)
	require.NoError(t, err)
	assert.Empty(t, routes, "102 is reserved and spent, 101 is spent: nothing is left to serve on")

	// Another org never saw the allocations.
	routes, err = r.Resolve(scopedCaller(8, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{101}, accountIDs(routes))
}

func TestResolver_MostSpecificAllocationApplies(t *testing.T) {
	src := &fakePoolSource{accounts: []model.ProviderAccount{reservedAccount(102, 100)}}
	projectCapped := model.ProviderAccountAllocation{ID: 1, AccountID: 102, Scope: model.AllocationScopeProject, TargetID: 9}
	projectCapped.LimitMonthlyRequests = 1
	teamWide := model.ProviderAccountAllocation{ID: 2, AccountID: 102, Scope: model.AllocationScopeTeam, TargetID: 3}
	orgWide := orgAllocation(3, 102, 7)
	allocs := &fakeAllocSource{allocs: []model.ProviderAccountAllocation{orgWide, teamWide, projectCapped}}
	tracker := NewAccountAllocationTracker(nil)
	r := newAllocResolver(t, src, allocs, tracker)
	ctx := scopedCaller(7, 3, 9)

	routes, err := r.Resolve(ctx, "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	require.NotNil(t, routes[0].Allocation)
	assert.EqualValues(t, 1, routes[0].Allocation.ID, "the project allocation outranks the team and org ones")

	require.NoError(t, tracker.Record(ctx, AllocationKey{AccountID: 102, Scope: model.AllocationScopeProject, TargetID: 9}, 1, 0))
	routes, err = r.Resolve(ctx, "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.EqualValues(t, 2, routes[0].Allocation.ID, "a spent project allocation falls back to the team one")

	// A team member on another project has the team allocation; a member of
	// another team has the org one.
	routes, err = r.Resolve(scopedCaller(7, 3, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.EqualValues(t, 2, routes[0].Allocation.ID)
	routes, err = r.Resolve(scopedCaller(7, 4, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.EqualValues(t, 3, routes[0].Allocation.ID)
}

func TestResolver_AllocationLeadsSessionBindingAndWeight(t *testing.T) {
	// The bound account is the heavier one; the allocated account is nearly
	// weightless. Policy wins over cache warmth.
	src := &fakePoolSource{accounts: []model.ProviderAccount{sharedAccount(101, 100), sharedAccount(102, 1)}}
	allocs := &fakeAllocSource{allocs: []model.ProviderAccountAllocation{orgAllocation(1, 102, 7)}}
	r := newAllocResolver(t, src, allocs, nil)
	affinity := NewAccountAffinity(nil)
	r.SetAccountPool(src, nil, nil, affinity)
	ctx := scopedCaller(7, 0, 0)
	sess := AffinityKey("pck", "sess")
	require.NoError(t, affinity.Bind(ctx, 11, sess, 101, time.Minute))

	routes, err := r.Resolve(ContextWithAffinity(ctx, sess), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{102, 101}, accountIDs(routes))
	assert.False(t, routes[0].AffinityHit)
	assert.True(t, routes[1].AffinityHit, "the binding is kept on the account it names, it only no longer leads")

	// A caller the allocation does not cover keeps the binding's order.
	routes, err = r.Resolve(ContextWithAffinity(scopedCaller(8, 0, 0), sess), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{101, 102}, accountIDs(routes))
	assert.True(t, routes[0].AffinityHit)
}

func TestResolver_AllocationLoadFailureAndRewiring(t *testing.T) {
	src := &fakePoolSource{accounts: []model.ProviderAccount{sharedAccount(101, 100), reservedAccount(102, 100)}}
	allocs := &fakeAllocSource{err: errors.New("dial tcp: connection refused")}
	r := newAllocResolver(t, src, allocs, nil)

	_, err := r.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.ErrorIs(t, err, ErrResolveDegraded)
	assert.Contains(t, err.Error(), "load plan pool of provider pool",
		"without the allocations a reserved account would pass for a shared one")

	// Wiring the source again is the invalidation: the next load sees it.
	allocs.err = nil
	allocs.allocs = []model.ProviderAccountAllocation{orgAllocation(1, 102, 7)}
	r.SetAccountAllocations(allocs, nil)
	routes, err := r.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{102, 101}, accountIDs(routes))

	// A later allocation is cached with the pool until the next rewiring.
	allocs.allocs = append(allocs.allocs, orgAllocation(2, 101, 7))
	routes, err = r.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Nil(t, routes[1].Allocation)
	r.SetAccountAllocations(allocs, nil)
	routes, err = r.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 2)
	require.NotNil(t, routes[0].Allocation)
	require.NotNil(t, routes[1].Allocation)
	assert.EqualValues(t, 2, routes[0].Allocation.ID)
	assert.EqualValues(t, 1, routes[1].Allocation.ID)

	// Without an allocation source nothing is directed and a reserved account
	// — whose takers cannot be known — stays out of the pool.
	plain := newPoolResolver(t, &mockProviderModelRepo{data: map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, poolProvider(poolProviderExtra), "")}}}, src, nil, nil, nil)
	routes, err = plain.Resolve(scopedCaller(7, 0, 0), "glm-5", 0)
	require.NoError(t, err)
	assert.Equal(t, []int64{101}, accountIDs(routes))
}

func TestResolver_AccountRouteCarriesThePreviousKey(t *testing.T) {
	t.Setenv("CROSSLINK_TEST_PREV_KEY", "prev-from-env")
	inAnHour := time.Now().Add(time.Hour)
	lastHour := time.Now().Add(-time.Hour)
	src := &fakePoolSource{accounts: []model.ProviderAccount{
		func() model.ProviderAccount {
			a := sharedAccount(101, 100)
			a.CredentialLifecycle = model.CredentialLifecycle{PrevAPIKey: "k-old", PrevKeyUntil: &inAnHour}
			return a
		}(),
		func() model.ProviderAccount {
			a := sharedAccount(102, 100)
			a.CredentialLifecycle = model.CredentialLifecycle{PrevAPIKey: "env://CROSSLINK_TEST_PREV_KEY", PrevKeyUntil: &inAnHour}
			return a
		}(),
		func() model.ProviderAccount {
			a := sharedAccount(103, 100)
			// The grace window closed but the row was not purged yet.
			a.CredentialLifecycle = model.CredentialLifecycle{PrevAPIKey: "k-stale", PrevKeyUntil: &lastHour}
			return a
		}(),
		func() model.ProviderAccount {
			a := sharedAccount(104, 100)
			a.CredentialLifecycle = model.CredentialLifecycle{PrevAPIKey: "env://CROSSLINK_TEST_PREV_KEY_MISSING", PrevKeyUntil: &inAnHour}
			return a
		}(),
	}}
	resolver := secret.NewSecretResolver(time.Minute)
	resolver.Register(secret.NewEnvSecretStore())
	rows := map[string][]model.ProviderModel{"glm-5": {poolMapping(1, "glm-5", "glm-5", 10, poolProvider(poolProviderExtra), "")}}
	reg := provider.NewRegistry()
	reg.Register("pool", &mockProvider{name: "pool"})
	r := NewResolver(reg, &mockProviderModelRepo{data: rows}, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, resolver, nil)
	r.SetAccountPool(src, nil, nil, nil)

	routes, err := r.Resolve(context.Background(), "glm-5", 0)
	require.NoError(t, err)
	require.Len(t, routes, 4, "an unresolvable previous key costs the fallback, never the account")
	byID := map[int64]*RouteResult{}
	for _, rt := range routes {
		byID[rt.AccountID] = rt
	}
	now := time.Now()
	prev, ok := byID[101].PreviousKey(now)
	require.True(t, ok)
	assert.Equal(t, "k-old", prev)
	assert.Equal(t, inAnHour.Unix(), byID[101].PrevKeyUntil.Unix())
	prev, ok = byID[102].PreviousKey(now)
	require.True(t, ok)
	assert.Equal(t, "prev-from-env", prev, "env:// references resolve like the account key does")

	for _, id := range []int64{103, 104} {
		_, ok := byID[id].PreviousKey(now)
		assert.False(t, ok, "account %d has no usable previous key", id)
		assert.Empty(t, byID[id].PrevAPIKey)
	}
	assert.Equal(t, "k", byID[104].ProviderRow.APIKey, "the current key stands alone")

	// After the window the route no longer offers the previous key.
	_, ok = byID[101].PreviousKey(inAnHour.Add(time.Second))
	assert.False(t, ok)
}

type unrelatedCtxKey struct{}

func TestCallerScopeContext(t *testing.T) {
	assert.Equal(t, model.CallerScope{}, CallerScopeFrom(context.Background()), "no scope: all zero")

	scope := model.CallerScope{OrgID: 7, TeamID: 3, ProjectID: 9}
	ctx := ContextWithCallerScope(context.Background(), scope)
	assert.Equal(t, scope, CallerScopeFrom(ctx))
	assert.Equal(t, model.CallerScope{}, CallerScopeFrom(context.WithValue(context.Background(), unrelatedCtxKey{}, 1)),
		"an unrelated context value is not a scope")
}
