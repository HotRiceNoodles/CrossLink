package router

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedSuccessRepo answers with one mapping, and holds its first call until
// released — so the callers that arrive behind it queue on its single-flight
// probe.
type gatedSuccessRepo struct {
	calls int64
	gate  chan struct{}
}

func (m *gatedSuccessRepo) FindByModelName(_ context.Context, _ string, _ int64) ([]model.ProviderModel, error) {
	if atomic.AddInt64(&m.calls, 1) == 1 {
		<-m.gate
	}
	return []model.ProviderModel{
		{ID: 1, ProviderModel: "glm-a", InputPrice: 1, OutputPrice: 2, Weight: 1, Status: 1,
			Provider: model.Provider{Name: "zhipu", Status: 1}},
	}, nil
}

// The callers that waited for one probe used to be handed the very routes the
// owner was handed — and each other's. A route is priced in place for the
// request that holds it (priceRoutes, Reprice), so at a cold start, or right
// after an invalidation, concurrent requests wrote each other's prices.
func TestResolver_ProbeWaitersHoldTheirOwnRoutes(t *testing.T) {
	t.Parallel()
	reg := provider.NewRegistry()
	reg.Register("zhipu", &mockProvider{name: "zhipu"})
	repo := &gatedSuccessRepo{gate: make(chan struct{})}
	r := NewResolver(reg, repo, provider.NewHealthTracker(), map[StrategyName]RoutingStrategy{
		StrategyWeightedRandom: &WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	ctx := context.Background()

	const n = 16
	results := make([][]*RouteResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = r.Resolve(ctx, "m", 0)
	}()
	// The owner registered its probe and is parked in the repo.
	require.Eventually(t, func() bool {
		r.probesMu.Lock()
		defer r.probesMu.Unlock()
		return len(r.probes) > 0
	}, 5*time.Second, time.Millisecond)

	// The waiters each find the owner's probe and park on it. One that has not
	// got there by the time the owner finishes resolves from the cache instead;
	// the assertions hold for it too.
	for i := 1; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = r.Resolve(ctx, "m", 0)
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(repo.gate)
	wg.Wait()

	assert.EqualValues(t, 1, atomic.LoadInt64(&repo.calls), "one lookup for the whole burst: the copies cost no extra queries")
	seen := map[*RouteResult]bool{}
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		require.Len(t, results[i], 1)
		rt := results[i][0]
		assert.False(t, seen[rt], "caller %d was handed a route another caller holds", i)
		seen[rt] = true
		assert.Equal(t, 1.0, rt.InputPrice, "the copy carries the mapping's price")
	}
	// What one request writes into its route is not what the others read.
	results[0][0].InputPrice = 99
	for i := 1; i < n; i++ {
		assert.Equal(t, 1.0, results[i][0].InputPrice, "caller %d reads the price caller 0 wrote", i)
	}
}
