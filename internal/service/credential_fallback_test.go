package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The previous key of a rotation (migration 000140): inside its grace window
// it stands in for a new key the upstream refuses.

type stampCall struct {
	providerID, accountID int64
	at                    time.Time
}

type recordingStamper struct {
	mu     sync.Mutex
	stamps []stampCall
}

func (r *recordingStamper) StampPrevKeyUsed(_ context.Context, providerID, accountID int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stamps = append(r.stamps, stampCall{providerID, accountID, at})
	return nil
}

func (r *recordingStamper) all() []stampCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stampCall(nil), r.stamps...)
}

var errNewKeyRefused = upstreamErr(401, "1001", "new key refused", provider.ErrorAuth)

// rotatedRoute is one pool account whose key was just rotated: the new key is
// in place, the previous one is in its grace window.
func rotatedRoute(name string, id int64) *router.RouteResult {
	route := poolAccount(name, id)
	route.ProviderRow.ID = 11
	route.ProviderRow.APIKey = "new-key"
	route.PrevAPIKey, route.PrevKeyUntil = "old-key", time.Now().Add(time.Hour)
	return route
}

// keyProbe answers with the keys it was called under, refusing the new key.
type keyProbe struct{ keys []string }

func (p *keyProbe) call(_ context.Context, route *router.RouteResult) (any, error) {
	p.keys = append(p.keys, route.ProviderRow.APIKey)
	if route.ProviderRow.APIKey == "new-key" {
		return nil, errNewKeyRefused
	}
	return "ok", nil
}

func TestPreviousKey_RetriesOnceWithTheRotatedOutKey(t *testing.T) {
	stamper := &recordingStamper{}
	SetPlanPoolRuntime(&PlanPoolRuntime{PrevKeyStamper: stamper})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	route := rotatedRoute("pool", 7)
	probe := &keyProbe{}

	result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, probe.call)

	require.Nil(t, result.FinalError)
	assert.Equal(t, "ok", result.Response)
	assert.Equal(t, []string{"new-key", "old-key"}, probe.keys)
	assert.Same(t, route, result.Route)
	assert.Equal(t, 0, result.FallbackCount, "the retry is inside the attempt: no fallback, no switch")
	require.Len(t, result.Attempts, 1)
	assert.True(t, result.Attempts[0].Success)
	assert.Equal(t, "new-key", route.ProviderRow.APIKey, "the route itself is not rewritten")
	assert.Equal(t, "old-key", route.PrevAPIKey)
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(provider.AccountHealthKey("pool", 7), "glm-5"),
		"a refused new key inside the grace window opens no circuit")
	assert.Equal(t, provider.CircuitClosed, health.CircuitState("pool", "glm-5"))

	require.Eventually(t, func() bool {
		s := stamper.all()
		return len(s) == 1 && s[0].providerID == 11 && s[0].accountID == 7 && !s[0].at.IsZero()
	}, 3*time.Second, 10*time.Millisecond, "the credential is stamped as 'the new key is not accepted'")
}

func TestPreviousKey_BothRefusedReportsTheCurrentKey(t *testing.T) {
	SetPlanPoolRuntime(&PlanPoolRuntime{PrevKeyStamper: &recordingStamper{}})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{})
	route := rotatedRoute("pool", 7)
	errOld := upstreamErr(403, "1002", "old key refused", provider.ErrorAuth)
	var keys []string

	result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, func(_ context.Context, rt *router.RouteResult) (any, error) {
		keys = append(keys, rt.ProviderRow.APIKey)
		if rt.ProviderRow.APIKey == "new-key" {
			return nil, errNewKeyRefused
		}
		return nil, errOld
	})

	assert.Equal(t, []string{"new-key", "old-key"}, keys, "exactly one retry")
	assert.ErrorIs(t, result.FinalError, errNewKeyRefused, "the error to act on is the current key's")
	assert.NotErrorIs(t, result.FinalError, errOld)
	assert.Nil(t, result.Route)
}

func TestPreviousKey_IsNotUsedOutsideItsCase(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*router.RouteResult)
		err    error
	}{
		{"window closed", func(r *router.RouteResult) { r.PrevKeyUntil = time.Now().Add(-time.Minute) }, errNewKeyRefused},
		{"no previous key", func(r *router.RouteResult) { r.PrevAPIKey, r.PrevKeyUntil = "", time.Time{} }, errNewKeyRefused},
		{"another error class", func(r *router.RouteResult) {}, upstreamErr(500, "500", "upstream down", provider.ErrorServer)},
		// The page came back typed as a refused credential; it says nothing
		// about the key, so the old one is not worth a second round trip.
		{"a 403 page from a proxy", func(r *router.RouteResult) {}, provider.ErrorFromResponse(403, []byte("<html><body><h1>403 Forbidden</h1></body></html>"), nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetPlanPoolRuntime(&PlanPoolRuntime{})
			t.Cleanup(func() { SetPlanPoolRuntime(nil) })
			engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{})
			route := rotatedRoute("pool", 7)
			tc.mutate(route)
			var keys []string
			result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, func(_ context.Context, rt *router.RouteResult) (any, error) {
				keys = append(keys, rt.ProviderRow.APIKey)
				return nil, tc.err
			})
			assert.Equal(t, []string{"new-key"}, keys)
			assert.ErrorIs(t, result.FinalError, tc.err)
		})
	}
}

func TestPreviousKey_ServesAProviderKeyToo(t *testing.T) {
	stamper := &recordingStamper{}
	SetPlanPoolRuntime(&PlanPoolRuntime{PrevKeyStamper: stamper})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{})
	route := makeRoute("plain")
	route.ProviderRow.APIKey = "new-key"
	route.PrevAPIKey, route.PrevKeyUntil = "old-key", time.Now().Add(time.Hour)
	probe := &keyProbe{}

	result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, probe.call)

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"new-key", "old-key"}, probe.keys)
	require.Eventually(t, func() bool {
		s := stamper.all()
		return len(s) == 1 && s[0].providerID == 1 && s[0].accountID == 0
	}, 3*time.Second, 10*time.Millisecond, "account 0: the stamp goes to the provider's own key")
}

func TestPreviousKey_StreamRetriesBeforeTheFirstChunk(t *testing.T) {
	SetPlanPoolRuntime(&PlanPoolRuntime{PrevKeyStamper: &recordingStamper{}})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	route := rotatedRoute("pool", 7)
	var keys []string

	result := engine.ExecuteStream(context.Background(), []*router.RouteResult{route}, func(_ context.Context, rt *router.RouteResult) (<-chan domain.SSEChunk, error) {
		keys = append(keys, rt.ProviderRow.APIKey)
		if rt.ProviderRow.APIKey == "new-key" {
			return nil, errNewKeyRefused
		}
		ch := make(chan domain.SSEChunk, 1)
		ch <- domain.SSEChunk{Done: true}
		close(ch)
		return ch, nil
	})

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"new-key", "old-key"}, keys)
	require.NotNil(t, result.StreamCh)
	assert.Equal(t, 0, result.FallbackCount)
	require.Len(t, result.Attempts, 1)
	assert.True(t, result.Attempts[0].Success)
}

func TestPreviousKey_StampsAreThrottledPerCredential(t *testing.T) {
	var th prevKeyThrottle
	now := time.Now()
	assert.True(t, th.due(1, 7, now))
	assert.False(t, th.due(1, 7, now.Add(time.Minute)), "inside the gap")
	assert.True(t, th.due(1, 8, now.Add(time.Minute)), "another account of the same provider")
	assert.True(t, th.due(2, 7, now.Add(time.Minute)), "another provider")
	assert.True(t, th.due(1, 7, now.Add(prevKeyStampGap)), "the gap is over")
}

func TestPreviousKeyRoute(t *testing.T) {
	engine := &FallbackEngine{}
	route := rotatedRoute("pool", 7)

	prev := engine.previousKeyRoute(route, errNewKeyRefused)
	require.NotNil(t, prev)
	assert.Equal(t, "old-key", prev.ProviderRow.APIKey)
	assert.Equal(t, "new-key", route.ProviderRow.APIKey, "a shallow copy: the route keeps its key")
	assert.Equal(t, int64(7), prev.AccountID)
	assert.Equal(t, "old-key", prev.PrevAPIKey, "the copy still carries the rotation record")

	assert.Nil(t, engine.previousKeyRoute(route, upstreamErr(500, "500", "down", provider.ErrorServer)),
		"only a refused credential falls back")
	expired := rotatedRoute("pool", 7)
	expired.PrevKeyUntil = time.Now().Add(-time.Minute)
	assert.Nil(t, engine.previousKeyRoute(expired, errNewKeyRefused), "the grace window is over")
}

func TestSettlePlanAccount_RecordsTheAllocationShare(t *testing.T) {
	allocs := router.NewAccountAllocationTracker(nil)
	SetPlanPoolRuntime(&PlanPoolRuntime{Allocations: allocs})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	team := router.AllocationKey{AccountID: 7, Scope: model.AllocationScopeTeam, TargetID: 4}
	allocated := poolAccount("pool", 7)
	allocated.Allocation = &model.ProviderAccountAllocation{ID: 3, AccountID: 7, Scope: model.AllocationScopeTeam, TargetID: 4}

	SettlePlanAccount(context.Background(), allocated, 150)
	require.Eventually(t, func() bool {
		u, err := allocs.UsageMany(context.Background(), []router.AllocationKey{team})
		return err == nil && u[0].Requests == 1 && u[0].Tokens == 150
	}, 3*time.Second, 10*time.Millisecond, "counted even without a quota tracker")

	// A request served outside any allocation spends nobody's share.
	SettlePlanAccount(context.Background(), poolAccount("pool", 8), 10)
	time.Sleep(50 * time.Millisecond)
	u, err := allocs.UsageMany(context.Background(), []router.AllocationKey{{AccountID: 8, Scope: model.AllocationScopeTeam, TargetID: 4}})
	require.NoError(t, err)
	assert.Equal(t, model.AllocationUsage{}, u[0])
}
