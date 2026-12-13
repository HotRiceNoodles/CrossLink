package router

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubAliasResolver claims one alias name and reports every other name as a
// plain model, so Resolve falls through to the normal path for those.
type stubAliasResolver struct {
	name  string
	calls int
}

func (s *stubAliasResolver) ResolveAlias(_ context.Context, name string, _ int64) ([]*RouteResult, error, bool) {
	s.calls++
	if name != s.name {
		return nil, nil, false
	}
	return nil, ErrProRequired, true
}

func (s *stubAliasResolver) AliasMeta(_ context.Context, name string, _ int64) (AliasMeta, bool) {
	if name != s.name {
		return AliasMeta{}, false
	}
	return AliasMeta{Name: name, Modality: "text"}, true
}

func TestClassifyMappings_ReportsWhyEachMappingWasDropped(t *testing.T) {
	t.Parallel()
	on := model.Provider{ID: 1, Name: "on", Status: 1}
	off := model.Provider{ID: 2, Name: "off", Status: 0}
	ghost := model.Provider{ID: 3, Name: "ghost", Status: 1}
	mapping := func(id int64, upstream string, status int16, p model.Provider) model.ProviderModel {
		return model.ProviderModel{
			ID: id, ProviderID: p.ID, ModelName: "m", ProviderModel: upstream,
			Weight: 10, Priority: 1, Status: status, RoutingStrategy: "weighted_random", Provider: p,
		}
	}
	mappings := []model.ProviderModel{
		mapping(1, "fine", 1, on),
		mapping(2, "switched-off", 0, on),
		mapping(3, "provider-off", 1, off),
		mapping(4, "no-adapter", 1, ghost),
		mapping(5, "tripped", 1, on),
	}
	reg := provider.NewRegistry()
	reg.Register("on", &mockProvider{name: "on"})
	health := provider.NewHealthTracker()
	r := NewResolver(reg, nil, health, nil, nil, nil, nil, nil)
	health.RecordPersistentFailure("on", "tripped", "model", time.Minute)
	health.RecordCause("on", "tripped", "auth", "invalid api key")

	candidates, rejected := r.classifyMappings(mappings)

	require.Len(t, candidates, 1, "only the healthy, registered mapping stays routable")
	assert.Equal(t, "fine", candidates[0].ProviderModel)
	require.Len(t, rejected, 4)
	reasons := make([]CandidateRejectReason, len(rejected))
	for i, rj := range rejected {
		reasons[i] = rj.Reason
	}
	assert.Equal(t, []CandidateRejectReason{
		RejectMappingDisabled, RejectProviderDisabled, RejectProviderUnregistered, RejectCircuitOpen,
	}, reasons, "the mapping order is kept, one entry per dropped mapping")
	assert.Equal(t, "tripped", rejected[3].Model.ProviderModel)
	assert.Contains(t, rejected[3].Detail, "invalid api key", "an open circuit carries its recorded cause")
	assert.Empty(t, rejected[0].Detail, "only circuit rejects carry a detail")
}

func TestClassifyMappings_KeepsTheResolveErrorUnchanged(t *testing.T) {
	t.Parallel()
	on := model.Provider{ID: 1, Name: "on", Status: 1}
	m := model.ProviderModel{ID: 1, ProviderID: on.ID, ModelName: "m", ProviderModel: "up", Weight: 10, Priority: 1, Status: 1, Provider: on}
	reg := provider.NewRegistry()
	reg.Register("on", &mockProvider{name: "on"})
	health := provider.NewHealthTracker()
	r := NewResolver(reg, &mockProviderModelRepo{data: map[string][]model.ProviderModel{"m": {m}}}, health,
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, nil)
	health.RecordPersistentFailure("on", "up", "model", time.Minute)
	health.RecordCause("on", "up", "auth", "invalid api key")

	_, err := r.Resolve(context.Background(), "m", 0)

	// The reject list must feed resolvePlan's error exactly as the inline loop did.
	require.ErrorIs(t, err, ErrNoActiveProvider)
	assert.Contains(t, err.Error(), "no active provider for model: m (on circuit open")
	assert.Contains(t, err.Error(), "invalid api key")
}

func TestResolveModel_ResolvesANameWithoutConsultingAliases(t *testing.T) {
	t.Parallel()
	reg := provider.NewRegistry()
	reg.Register("pool", &mockProvider{name: "pool"})
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{
		"pool-model": {poolMapping(1, "pool-model", "glm", 10, poolProvider(""), "")},
	}}
	alias := &stubAliasResolver{name: "pool-model"}
	r := NewResolver(reg, repo, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, alias)
	ctx := context.Background()

	// Resolve still honours the alias: the stub claims the name and answers for it.
	routes, err := r.Resolve(ctx, "pool-model", 0)
	assert.ErrorIs(t, err, ErrProRequired)
	assert.Empty(t, routes)
	calls := alias.calls
	assert.Equal(t, 1, calls)

	// resolveModel is the plain-model path: the same name resolves to its mapping
	// and the alias resolver is not consulted. This is what lets a capability
	// member look up its model without recursing into another alias.
	routes, err = r.resolveModel(ctx, "pool-model", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, "glm", routes[0].ProviderModel)
	assert.Equal(t, calls, alias.calls)
}

func TestResolve_UnmatchedAliasNameFallsThroughToTheModel(t *testing.T) {
	t.Parallel()
	reg := provider.NewRegistry()
	reg.Register("pool", &mockProvider{name: "pool"})
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{
		"pool-model": {poolMapping(1, "pool-model", "glm", 10, poolProvider(""), "")},
	}}
	alias := &stubAliasResolver{name: "some-other-alias"}
	r := NewResolver(reg, repo, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, alias)

	// Twice: once through the DB path, once through the cache-hit path. The alias
	// lookup runs on every request; an unmatched name is always a plain model.
	for round := 0; round < 2; round++ {
		routes, err := r.Resolve(context.Background(), "pool-model", 0)
		require.NoError(t, err)
		require.Len(t, routes, 1)
		assert.Equal(t, "glm", routes[0].ProviderModel)
	}
	assert.Equal(t, 2, alias.calls)
}
