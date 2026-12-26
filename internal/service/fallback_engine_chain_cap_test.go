package service

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A non-streaming chain is bounded in time, as a stream is: each attempt has
// its own cap (gateway.provider_timeout), and a chain of N routes could hold
// one request for N of them. The cap is the stream's, stream_max_duration.
// These set package state: no t.Parallel.
func TestExecuteNonStream_ChainCapEndsTheChain(t *testing.T) {
	prev := StreamMaxDuration()
	t.Cleanup(func() { SetStreamMaxDuration(prev) })
	SetStreamMaxDuration(80 * time.Millisecond)

	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	calls := map[string]int{}
	started := time.Now()
	result := engine.ExecuteNonStream(context.Background(), makeRoutes("a", "b"), func(ctx context.Context, route *router.RouteResult) (any, error) {
		calls[route.Provider.Name()]++
		select {
		case <-time.After(2 * time.Second):
			return "late", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	require.ErrorIs(t, result.FinalError, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), time.Second, "the chain ends when the cap passes")
	assert.Equal(t, map[string]int{"a": 1}, calls, "the next route is never asked: there is no time left for it")
	assert.True(t, provider.AttemptTimeout(result.FinalError), "a chain that ran out of time answers 504, as one where no route answered in time")
	require.Len(t, result.Attempts, 1)
	assert.Empty(t, result.Attempts[0].ErrorType, "nothing is held against the route: the cap is not its failure")
	assert.True(t, health.IsHealthyModel("a", "test-model"))
}

// The cap is the chain's, and is not shared out among the attempts: each
// attempt keeps the whole budget it is allowed (gateway.provider_timeout).
// Made a deadline on the chain's context it would have been — perProviderCtx
// splits a parent's remaining time between the attempts still to come — and a
// long generation was cut short on every route of a long chain.
func TestExecuteNonStream_ChainCapIsNotAnAttemptBudget(t *testing.T) {
	prev := StreamMaxDuration()
	t.Cleanup(func() { SetStreamMaxDuration(prev) })
	SetStreamMaxDuration(40 * time.Second) // two routes: a deadline split would leave each 20 s

	var budget time.Duration
	engine := NewFallbackEngine(nil, router.FallbackConfig{})
	engine.ExecuteNonStream(context.Background(), makeRoutes("a", "b"), func(ctx context.Context, _ *router.RouteResult) (any, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "an attempt always has its own deadline")
		budget = time.Until(deadline)
		return nil, &provider.ProviderError{StatusCode: 503, ErrorType: provider.ErrorServer}
	})
	assert.Greater(t, budget, 25*time.Second, "the first attempt keeps its own budget of %s, not a share of the chain's 40 s", effectivePerProviderTimeout())
	assert.LessOrEqual(t, budget, effectivePerProviderTimeout(), "and never more than that")
}

func TestExecuteNonStream_NoChainCap(t *testing.T) {
	prev := StreamMaxDuration()
	t.Cleanup(func() { SetStreamMaxDuration(prev) })
	SetStreamMaxDuration(0)

	engine := NewFallbackEngine(nil, router.FallbackConfig{})
	result := engine.ExecuteNonStream(context.Background(), makeRoutes("a"), func(ctx context.Context, _ *router.RouteResult) (any, error) {
		select {
		case <-time.After(120 * time.Millisecond):
			return "ok", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	require.NoError(t, result.FinalError)
	assert.Equal(t, "ok", result.Response, "uncapped, a slow answer is still an answer")
}

// The cap is the chain's, not one attempt's: what each route did with the time
// it had stays its own record. A route that fails inside the cap is still a
// failure.
func TestExecuteNonStream_ChainCapKeepsRealFailures(t *testing.T) {
	prev := StreamMaxDuration()
	t.Cleanup(func() { SetStreamMaxDuration(prev) })
	SetStreamMaxDuration(5 * time.Second)

	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	result := engine.ExecuteNonStream(context.Background(), makeRoutes("a", "b"), func(_ context.Context, route *router.RouteResult) (any, error) {
		if route.Provider.Name() == "a" {
			return nil, &provider.ProviderError{StatusCode: 503, ErrorType: provider.ErrorServer}
		}
		return "ok", nil
	})
	require.NoError(t, result.FinalError)
	require.Len(t, result.Attempts, 2)
	assert.Equal(t, provider.ErrorServer, result.Attempts[0].ErrorType)
}
