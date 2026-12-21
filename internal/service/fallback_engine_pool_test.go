package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// poolAccount builds one account route of the plan pool under provider name.
func poolAccount(name string, id int64) *router.RouteResult {
	return &router.RouteResult{
		Provider:        &mockProvider{name: name},
		ProviderModel:   "glm-5",
		ProviderRow:     &model.Provider{ID: 1, AdapterType: "openai_compatible"},
		IsPlanPool:      true,
		AccountID:       id,
		AccountName:     fmt.Sprintf("acc-%d", id),
		PlanConfig:      provider.ParsePlanConfig([]byte(`{"plan_mode":true,"plan_preset":"zhipu_coding"}`)),
		PoolMaxSwitches: provider.DefaultPoolMaxSwitches,
	}
}

func poolAccounts(name string, ids ...int64) []*router.RouteResult {
	out := make([]*router.RouteResult, len(ids))
	for i, id := range ids {
		out[i] = poolAccount(name, id)
	}
	return out
}

func paygRoute(name string) *router.RouteResult {
	route := makeRoute(name)
	route.FallbackConfig = router.FallbackConfig{}
	return route
}

var errWindowExhausted = upstreamErr(429, "1308", "已达到 5小时 的使用上限", provider.ErrorRateLimit)

// planRuntime wires a cooldown store whose row writes are captured, so tests
// can see which accounts were taken out of rotation or put back.
func planRuntime() *capturingPersister {
	persister := &capturingPersister{}
	SetPlanPoolRuntime(&PlanPoolRuntime{Cooldowns: router.NewAccountCooldownStore(nil, persister)})
	return persister
}

// recordingCalls notes the (provider, account) of every real upstream call.
type recordingCalls struct {
	called []string
}

func (r *recordingCalls) note(route *router.RouteResult) {
	r.called = append(r.called, fmt.Sprintf("%s#%d", route.Provider.Name(), route.AccountID))
}

func TestPoolLoop_SwitchesAccountsTransparently(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{RetryOn: []string{"rate_limit"}, RetryDelayMs: 400})
	routes := poolAccounts("pool", 1, 2, 3)

	calls := &recordingCalls{}
	start := time.Now()
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		if route.AccountID < 3 {
			return nil, errWindowExhausted
		}
		return "ok", nil
	})
	elapsed := time.Since(start)

	require.Nil(t, result.FinalError)
	assert.Equal(t, "ok", result.Response)
	assert.Equal(t, []string{"pool#1", "pool#2", "pool#3"}, calls.called)
	assert.Same(t, routes[2], result.Route)
	assert.Equal(t, 2, result.FallbackCount, "two real attempts preceded the winner")
	assert.False(t, result.PlanOverflow, "the request never left the pool")

	// One request to the client: an in-pool switch does not wait out the retry
	// delay the mapping asks for between providers.
	assert.Less(t, elapsed, 300*time.Millisecond, "two switches would have cost 800ms of retry delay")

	require.Len(t, result.Attempts, 3)
	for i := 0; i < 2; i++ {
		a := result.Attempts[i]
		assert.Equal(t, "quota_5h", a.QuotaClass)
		assert.Equal(t, int64(i+1), a.AccountID)
		assert.Equal(t, fmt.Sprintf("acc-%d", i+1), a.AccountName)
		assert.Equal(t, 429, a.UpstreamStatus)
		assert.False(t, a.Skipped)
	}
	assert.True(t, result.Attempts[2].Success)
	assert.Equal(t, int64(3), result.Attempts[2].AccountID)

	// The failures belong to the accounts; the provider its sibling shares
	// stays healthy, and the winning account has no circuit at all.
	assert.Equal(t, provider.CircuitOpen, health.CircuitState(provider.AccountHealthKey("pool", 1), "glm-5"))
	assert.Equal(t, provider.CircuitOpen, health.CircuitState(provider.AccountHealthKey("pool", 2), "glm-5"))
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(provider.AccountHealthKey("pool", 3), "glm-5"))
	assert.Equal(t, provider.CircuitClosed, health.CircuitState("pool", "glm-5"))
}

func TestPoolLoop_SwitchCapStopsThePoolOnTheUpstreamVerdict(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	routes := poolAccounts("pool", 1, 2, 3, 4, 5)
	for _, r := range routes {
		r.PoolMaxSwitches = 2
	}

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		return nil, errWindowExhausted
	})

	assert.Equal(t, []string{"pool#1", "pool#2", "pool#3"}, calls.called, "the cap counts switches, so cap+1 accounts are tried")
	require.Len(t, result.Attempts, 5)
	for i, a := range result.Attempts {
		if i < 3 {
			assert.False(t, a.Skipped)
			continue
		}
		assert.True(t, a.Skipped)
		assert.Equal(t, "switch_budget", a.SkippedReason)
		assert.Equal(t, int64(i+1), a.AccountID)
	}
	// The client learns why the pool is out: the upstream's verdict, not the
	// engine's own bookkeeping about the remaining accounts.
	assert.ErrorIs(t, result.FinalError, errWindowExhausted)
	assert.Nil(t, result.Route)
}

func TestPoolLoop_SwitchCapSparesTheOverflowSlots(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	// One retry = two provider slots: the pool's and the overflow's. Three
	// failing accounts would exhaust a per-candidate budget; the pool spends
	// one slot plus two free switches and the overflow still gets its turn.
	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{MaxRetries: 1, RetryOn: []string{"rate_limit"}})
	routes := append(poolAccounts("pool", 1, 2, 3, 4), paygRoute("payg"))
	for _, r := range routes[:4] {
		r.PoolMaxSwitches = 2
	}

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		if route.IsPlanPool {
			return nil, errWindowExhausted
		}
		return "ok", nil
	})

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"pool#1", "pool#2", "pool#3", "payg#0"}, calls.called)
	assert.Equal(t, "switch_budget", result.Attempts[3].SkippedReason)
	assert.True(t, result.PlanOverflow, "the request left the pool for pay-as-you-go")
	assert.Equal(t, 3, result.FallbackCount)
	assert.Equal(t, "payg", result.Route.Provider.Name())
}

func TestPoolLoop_SkippedCandidatesCostNothing(t *testing.T) {
	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{MaxRetries: 1, RetryOn: []string{"rate_limit"}})

	cooling, limited, open := poolAccount("pool", 1), poolAccount("pool", 2), poolAccount("pool", 3)
	cooling.AccountState = router.AccountCooledDown
	limited.AccountState = router.AccountHardLimited
	health.RecordQuotaWindowCooldown(open.HealthKey(), open.ProviderModel, "account", time.Hour)

	// Three accounts are out and the fourth fails too: the one provider slot
	// the pool costs must still leave the overflow its own.
	routes := []*router.RouteResult{cooling, limited, open, poolAccount("pool", 4), paygRoute("payg")}
	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		if route.IsPlanPool {
			return nil, errWindowExhausted
		}
		return "ok", nil
	})

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"pool#4", "payg#0"}, calls.called)
	require.Len(t, result.Attempts, 5)
	wantReasons := []string{"cooling_down", "hard_limited", "circuit_open", "", ""}
	for i, want := range wantReasons {
		a := result.Attempts[i]
		assert.Equal(t, want != "", a.Skipped, "attempt %d skipped", i)
		assert.Equal(t, want, a.SkippedReason)
	}
	assert.Equal(t, 1, result.FallbackCount, "skips before the first attempt are not fallbacks")
	assert.Equal(t, int64(1), result.Attempts[0].AccountID)
	assert.True(t, result.PlanOverflow)
}

func TestPoolLoop_OnlySkipsLeft(t *testing.T) {
	health := provider.NewHealthTracker()
	// The provider's circuit is open: no account of the pool may be called,
	// whatever its own state.
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	first, second := poolAccount("pool", 1), poolAccount("pool", 2)
	health.RecordQuotaWindowCooldown("pool", "glm-5", "account", time.Hour)

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{first, second}, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		return "ok", nil
	})

	assert.Empty(t, calls.called)
	require.Len(t, result.Attempts, 2)
	assert.Equal(t, "circuit_open", result.Attempts[1].SkippedReason)
	require.Error(t, result.FinalError)
	assert.Contains(t, result.FinalError.Error(), "circuit breaker open")
	// With no real attempt, the attribution falls back to the last candidate.
	assert.Same(t, second, LastAttemptRoute(result, []*router.RouteResult{first, second}))
}

// TestPoolLoop_GateReleasesTheProviderLeaseItClaimed: the health gate checks
// the provider circuit first and the account's second. When the provider's is
// half-open the first check claims its single-flight probe lease; if the
// account's own circuit then refuses, no attempt follows to release that
// lease. A leaked lease would tell every later request the provider is being
// probed and starve the healthy siblings for good.
func TestPoolLoop_GateReleasesTheProviderLeaseItClaimed(t *testing.T) {
	health := provider.NewHealthTracker()
	health.UpdateConfig(3, 40*time.Millisecond)
	for i := 0; i < 3; i++ {
		health.RecordFailure("pool")
	}
	routes := poolAccounts("pool", 1, 2)
	for _, r := range routes {
		health.RecordQuotaWindowCooldown(r.HealthKey(), r.ProviderModel, "account", time.Hour)
	}
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	never := func(_ context.Context, route *router.RouteResult) (any, error) {
		t.Fatalf("account %d must not be called: both its circuits are open", route.AccountID)
		return nil, nil
	}

	result := engine.ExecuteNonStream(context.Background(), routes, never)
	require.Len(t, result.Attempts, 2)
	for _, a := range result.Attempts {
		assert.Equal(t, "circuit_open", a.SkippedReason)
	}

	// The provider's cooldown lapses: the gate now gets past the provider and
	// must give the lease back each time the account refuses.
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, provider.CircuitHalfOpen, health.CircuitState("pool", "glm-5"))
	result = engine.ExecuteNonStream(context.Background(), routes, never)
	for _, a := range result.Attempts {
		assert.Equal(t, "circuit_open", a.SkippedReason)
	}

	// The lease is free: a caller can claim it. (A leaked lease would answer
	// false here — "another caller is probing" — for as long as the process
	// lives.)
	require.True(t, health.IsHealthyModel("pool", "glm-5"), "the provider's probe lease leaked")
	health.ClearProbe("pool", "glm-5")
}

func TestPoolLoop_HalfOpenAccountProbeRecovers(t *testing.T) {
	persister := planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	route := poolAccount("pool", 7)
	// The account's quota window ran out a moment ago and its cooldown has
	// lapsed: this request is the half-open probe.
	health.RecordQuotaWindowCooldown(route.HealthKey(), route.ProviderModel, "account", 10*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	route.AccountState = router.AccountHalfOpen

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, func(_ context.Context, r *router.RouteResult) (any, error) {
		calls.note(r)
		return "ok", nil
	})

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"pool#7"}, calls.called)
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(route.HealthKey(), route.ProviderModel), "the probe's success closed the circuit")
	// And the shared cooldown is lifted, so the other instances pick the
	// account up again too.
	var writes []capturedCooldown
	require.Eventually(t, func() bool {
		writes = persister.snapshot()
		return len(writes) == 1
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(7), writes[0].id)
	assert.Nil(t, writes[0].until, "a cleared cooldown has no deadline")
}

func TestPoolLoop_NonRetryableStopsTheChain(t *testing.T) {
	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	routes := poolAccounts("pool", 1, 2, 3)

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		return nil, upstreamErr(400, "", "messages: 'role' must be one of user, assistant or tool", provider.ErrorBadRequest)
	})

	assert.Equal(t, []string{"pool#1"}, calls.called, "the client's own bad request is not the next account's problem")
	require.Len(t, result.Attempts, 1)
	assert.Equal(t, "bad_request", string(result.Attempts[0].ErrorType))
	assert.Error(t, result.FinalError)
}

// A prompt over this model's context window is the model's limit, not the
// request's fault: the pool asks its other accounts for a model that may have
// a larger window, and holds the refusal against none of them.
func TestPoolLoop_ContextLengthMovesOn(t *testing.T) {
	health := provider.NewHealthTracker()
	engine := NewFallbackEngine(health, router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	routes := poolAccounts("pool", 1, 2, 3)

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		return nil, upstreamErr(400, "context_length_exceeded", "messages: input is too long", provider.ErrorBadRequest)
	})

	assert.Equal(t, []string{"pool#1", "pool#2", "pool#3"}, calls.called)
	require.Len(t, result.Attempts, 3)
	for _, attempt := range result.Attempts {
		assert.False(t, attempt.Persistent)
	}
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(routes[0].HealthKey(), routes[0].ProviderModel))
}

// countingGate is an OverflowGate that records its consultations.
type countingGate struct {
	calls  int
	routes [][]*router.RouteResult
	err    error
}

func (g *countingGate) BeforeOverflow(_ context.Context, remaining []*router.RouteResult) error {
	g.calls++
	g.routes = append(g.routes, remaining)
	return g.err
}

func TestPoolLoop_OverflowGateRunsOnceBeforeTheFirstPaygCandidate(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	// The chain returns to pay-as-you-go twice: the gate is about crossing
	// the boundary, not about each pay-as-you-go candidate.
	routes := []*router.RouteResult{poolAccount("pool", 1), poolAccount("pool", 2), paygRoute("payg-a"), paygRoute("payg-b")}
	gate := &countingGate{}
	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(WithOverflowGate(context.Background(), gate), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		if route.IsPlanPool || route.Provider.Name() == "payg-a" {
			return nil, errWindowExhausted
		}
		return "ok", nil
	})

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"pool#1", "pool#2", "payg-a#0", "payg-b#0"}, calls.called)
	assert.Equal(t, 1, gate.calls, "one reservation per request, however many pay-as-you-go candidates follow")
	require.Len(t, gate.routes, 1)
	require.Len(t, gate.routes[0], 2)
	assert.Equal(t, "payg-a", gate.routes[0][0].Provider.Name(), "the gate sees what it is paying for, from the first such candidate on")
	assert.True(t, result.PlanOverflow)
}

func TestPoolLoop_OverflowGateRefusalStopsTheChain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse error
		reason string
	}{
		{"budget exceeded", &OverflowBlockedError{Scope: "org:7", Err: ErrOverflowBudgetExceeded}, "overflow_budget_exceeded"},
		{"enforcement unavailable", &OverflowBlockedError{Err: ErrOverflowEnforcementUnavailable}, "budget_enforcement_unavailable"},
		{"any other refusal", errors.New("admission closed"), "overflow_blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
			routes := []*router.RouteResult{poolAccount("pool", 1), paygRoute("payg-a"), paygRoute("payg-b")}
			gate := &countingGate{err: tc.refuse}
			calls := &recordingCalls{}
			result := engine.ExecuteNonStream(WithOverflowGate(context.Background(), gate), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
				calls.note(route)
				return nil, errWindowExhausted
			})

			assert.Equal(t, []string{"pool#1"}, calls.called, "no pay-as-you-go call without the gate's consent")
			require.Len(t, result.Attempts, 2)
			assert.True(t, result.Attempts[1].Skipped)
			assert.Equal(t, tc.reason, result.Attempts[1].SkippedReason)
			assert.True(t, result.OverflowBlocked)
			assert.ErrorIs(t, result.FinalError, tc.refuse)
			assert.False(t, result.PlanOverflow)
			assert.Equal(t, 1, gate.calls)
		})
	}
}

func TestPoolLoop_FailedOverflowStillCountsAsOverflow(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	// The pool is exhausted, the gate lets the request into pay-as-you-go,
	// and that call fails too: the plan attempts were made and the budget
	// was reserved, so the usage row must record the request as an overflow.
	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"server", "rate_limit"}})
	routes := []*router.RouteResult{poolAccount("pool", 1), paygRoute("payg")}
	gate := &countingGate{}
	result := engine.ExecuteNonStream(WithOverflowGate(context.Background(), gate), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		if route.IsPlanPool {
			return nil, errWindowExhausted
		}
		return nil, upstreamErr(500, "", "boom", provider.ErrorServer)
	})

	require.Error(t, result.FinalError)
	assert.Equal(t, 1, gate.calls)
	assert.True(t, result.PlanOverflow)
	assert.False(t, result.OverflowBlocked)
	assert.Equal(t, "payg", LastAttemptRoute(result, routes).Provider.Name(), "and it is the pay-as-you-go call that failed last")
}

func TestPoolLoop_NoGateOutsideAPoolStart(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	// A chain that starts pay-as-you-go was budget-reserved at admission like
	// any other request; its later use of a pool is not an overflow.
	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"server", "rate_limit"}})
	routes := []*router.RouteResult{paygRoute("payg"), poolAccount("pool", 1), paygRoute("payg-b")}
	gate := &countingGate{}
	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(WithOverflowGate(context.Background(), gate), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		if route.IsPlanPool {
			return nil, errWindowExhausted
		}
		return nil, upstreamErr(500, "", "boom", provider.ErrorServer)
	})

	assert.Error(t, result.FinalError)
	assert.Equal(t, []string{"payg#0", "pool#1", "payg-b#0"}, calls.called, "the chain ran through the pool to its end")
	assert.Equal(t, 0, gate.calls)
	assert.False(t, result.PlanOverflow)
}

func TestPoolLoop_TimeIsSlicedPerProviderSegment(t *testing.T) {
	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	routes := []*router.RouteResult{poolAccount("pool", 1), poolAccount("pool", 2), poolAccount("pool", 3), paygRoute("payg")}

	parent, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	var poolDeadlines []time.Time
	var paygDeadline time.Time
	result := engine.ExecuteNonStream(parent, routes, func(ctx context.Context, route *router.RouteResult) (any, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "every attempt carries a deadline")
		if route.IsPlanPool {
			poolDeadlines = append(poolDeadlines, deadline)
			return nil, errWindowExhausted
		}
		paygDeadline = deadline
		return "ok", nil
	})
	require.Nil(t, result.FinalError)

	// Half the budget for the pool, however many accounts it tries: the three
	// accounts share one slice instead of cutting it in three.
	require.Len(t, poolDeadlines, 3)
	for _, d := range poolDeadlines[1:] {
		assert.WithinDuration(t, poolDeadlines[0], d, time.Millisecond, "the accounts of a pool share one slice")
	}
	half := 10 * time.Second
	assert.GreaterOrEqual(t, poolDeadlines[0].Sub(start), half-time.Second)
	assert.Less(t, poolDeadlines[0].Sub(start), half+time.Second)
	// The overflow gets what is left, not a third of the first half.
	assert.Greater(t, paygDeadline.Sub(poolDeadlines[0]), 7*time.Second)
	assert.LessOrEqual(t, paygDeadline.Sub(start), 20*time.Second)
}

func TestPoolLoop_MaxRetriesCountsProvidersNotAccounts(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{MaxRetries: 1, RetryOn: []string{"rate_limit"}})
	routes := append(poolAccounts("pool-a", 1, 2, 3), poolAccounts("pool-b", 4)...)

	calls := &recordingCalls{}
	result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		return nil, errWindowExhausted
	})

	// One retry = two providers. The first pool is one of them: all of its
	// accounts are tried, and the second pool gets the other slot.
	assert.Equal(t, []string{"pool-a#1", "pool-a#2", "pool-a#3", "pool-b#4"}, calls.called)
	require.Len(t, result.Attempts, 4)
	assert.Error(t, result.FinalError)

	// A third provider is past the retry budget and is not attempted.
	engine = NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{MaxRetries: 1, RetryOn: []string{"rate_limit"}})
	routes = append(routes, poolAccount("pool-c", 9))
	calls = &recordingCalls{}
	result = engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		calls.note(route)
		return nil, errWindowExhausted
	})
	assert.Equal(t, []string{"pool-a#1", "pool-a#2", "pool-a#3", "pool-b#4"}, calls.called)
	assert.Len(t, result.Attempts, 4, "a candidate past the budget is not recorded as an attempt")
}

func TestPoolLoop_StreamSwitchesAccounts(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{RetryOn: []string{"rate_limit"}})
	routes := poolAccounts("pool", 1, 2, 3)
	calls := &recordingCalls{}
	result := engine.ExecuteStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		calls.note(route)
		if route.AccountID < 3 {
			return nil, errWindowExhausted
		}
		ch := make(chan domain.SSEChunk, 1)
		ch <- domain.SSEChunk{Done: true}
		close(ch)
		return ch, nil
	})

	require.Nil(t, result.FinalError)
	assert.Equal(t, []string{"pool#1", "pool#2", "pool#3"}, calls.called)
	require.NotNil(t, result.StreamCh)
	assert.Equal(t, 2, result.FallbackCount)
	require.Len(t, result.Attempts, 3)
	assert.Equal(t, "quota_5h", result.Attempts[0].QuotaClass)
	assert.Equal(t, int64(3), result.Attempts[2].AccountID)
}

// A pool stream must outlive the connect phase. The loop returns as soon as the
// stream is up, so nothing it opened may cancel the upstream request afterwards:
// the per-segment time slice used to be released on that return, cutting every
// pool stream right after its first burst (stream_interrupted to the client).
// Both upstream protocols are covered: the branch sits above the adapters, so
// neither one is spared.
func TestPoolLoop_StreamSurvivesConnect(t *testing.T) {
	planRuntime()
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	cases := []struct {
		name    string
		adapter func(*testing.T, string) provider.Provider
		first   string
		rest    string
	}{
		{
			name: "openai_compatible",
			adapter: func(_ *testing.T, baseURL string) provider.Provider {
				return provider.NewOpenAICompatible("pool", baseURL, 5*time.Second)
			},
			first: "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"}}]}\n\n",
			rest: "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		},
		{
			name: "anthropic",
			adapter: func(t *testing.T, baseURL string) provider.Provider {
				p, err := provider.NewAnthropicProvider("pool", baseURL, "k", []byte(`{"api_version":"2023-06-01"}`), 5*time.Second)
				require.NoError(t, err)
				return p
			},
			first: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"glm-5\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hel\"}}\n\n",
			rest: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"lo\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":3}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The upstream sends its first burst with the headers, then holds the rest
			// until the test releases it — after ExecuteStream has already returned.
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.first)
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, tc.rest)
			}))
			t.Cleanup(srv.Close)

			route := poolAccount("pool", 1)
			route.Provider = tc.adapter(t, srv.URL)
			engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{})
			req := &domain.OpenAIRequest{Model: "glm-5", Stream: true, Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
			result := engine.ExecuteStream(context.Background(), []*router.RouteResult{route}, func(ctx context.Context, r *router.RouteResult) (<-chan domain.SSEChunk, error) {
				return r.Provider.StreamChat(ctx, req, "k")
			})
			require.Nil(t, result.FinalError)
			close(release)

			type outcome struct {
				text string
				done bool
			}
			out := make(chan outcome, 1)
			go func() {
				var o outcome
				var text strings.Builder
				for chunk := range result.StreamCh {
					if chunk.Done {
						o.done = true
						continue
					}
					if chunk.Chunk != nil && len(chunk.Chunk.Choices) > 0 {
						text.WriteString(chunk.Chunk.Choices[0].Delta.Content)
					}
				}
				o.text = text.String()
				out <- o
			}()
			select {
			case o := <-out:
				assert.True(t, o.done, "the pool stream must reach its terminal event")
				assert.Equal(t, "hello", o.text)
			case <-time.After(5 * time.Second):
				t.Fatal("pool stream never terminated")
			}
		})
	}
}

func TestPoolLoop_UpstreamHeaderPolicyRidesTheCallContext(t *testing.T) {
	engine := NewFallbackEngine(nil, router.FallbackConfig{})
	policy := &provider.UpstreamHeaderPolicy{UserAgentMode: provider.UserAgentOverride, UserAgentValue: "claude-cli/2.1"}
	route := poolAccount("pool", 1)
	route.UpstreamHeaders = policy

	var got *provider.UpstreamHeaderPolicy
	result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, func(ctx context.Context, _ *router.RouteResult) (any, error) {
		got = provider.UpstreamHeadersFrom(ctx)
		return "ok", nil
	})

	require.Nil(t, result.FinalError)
	assert.Same(t, policy, got)
}

func TestPoolAttemptBudget_PricesByProviderSegment(t *testing.T) {
	a1, a2, a3 := poolAccount("pool-a", 1), poolAccount("pool-a", 2), poolAccount("pool-a", 3)
	a1.PoolMaxSwitches = 1
	b1, b2 := poolAccount("pool-b", 1), poolAccount("pool-b", 2)

	t.Run("a pool costs one slot and its switches are capped", func(t *testing.T) {
		b := newPoolAttemptBudget([]*router.RouteResult{a1, a2, a3}, 0)
		assert.Equal(t, 1, b.crossLeft)
		assert.Equal(t, costCross, b.classify(a1))
		b.charge(a1, costCross)
		assert.Equal(t, costSwitch, b.classify(a2))
		b.charge(a2, costSwitch)
		assert.Equal(t, costSkip, b.classify(a3), "a1's pool allows one switch")
		assert.Equal(t, 0, b.crossLeft)
		assert.Equal(t, 0, b.switchesLeft)
	})

	t.Run("switches reset on entering another provider", func(t *testing.T) {
		b := newPoolAttemptBudget([]*router.RouteResult{a1, b1, b2}, 0)
		assert.Equal(t, 2, b.crossLeft)
		assert.Equal(t, costCross, b.classify(a1))
		b.charge(a1, costCross)
		assert.Equal(t, costCross, b.classify(b1), "another provider is a full attempt")
		b.charge(b1, costCross)
		assert.Equal(t, costSwitch, b.classify(b2))
		b.charge(b2, costSwitch)
		assert.Equal(t, 0, b.crossLeft)
		assert.Equal(t, provider.DefaultPoolMaxSwitches-1, b.switchesLeft, "pool-b's cap applies to pool-b")
	})

	t.Run("the provider's own key is a full attempt, not a switch", func(t *testing.T) {
		plain := makeRoute("pool-a")
		b := &poolAttemptBudget{crossLeft: 1, switchesLeft: 5, lastProvider: "pool-a", lastAccount: 1, attempted: true}
		assert.Equal(t, costCross, b.classify(plain))
		assert.Equal(t, costSwitch, b.classify(a2), "whereas another account of the pool is a switch")
	})

	t.Run("MaxRetries caps provider slots, never the switches", func(t *testing.T) {
		b := newPoolAttemptBudget([]*router.RouteResult{a1, a2, a3, b1}, 1)
		assert.Equal(t, 2, b.crossLeft)
		b.charge(a1, b.classify(a1))
		b.charge(a2, b.classify(a2))
		assert.Equal(t, costSkip, b.classify(a3))
		assert.Equal(t, costCross, b.classify(b1))
		b.charge(b1, costCross)
		assert.Equal(t, costStop, b.classify(poolAccount("pool-c", 1)), "a third provider is past MaxRetries")
	})

	t.Run("a route without a cap gets the default", func(t *testing.T) {
		bare := poolAccount("pool-x", 1)
		bare.PoolMaxSwitches = 0
		b := newPoolAttemptBudget([]*router.RouteResult{bare}, 0)
		b.charge(bare, costCross)
		assert.Equal(t, provider.DefaultPoolMaxSwitches, b.switchesLeft)
	})
}

func TestCountProviderSegments(t *testing.T) {
	seg := func(names ...string) []*router.RouteResult { return makeRoutes(names...) }
	assert.Equal(t, 0, countProviderSegments(nil))
	assert.Equal(t, 1, countProviderSegments(seg("a", "a", "a")))
	assert.Equal(t, 2, countProviderSegments(seg("a", "a", "b")))
	assert.Equal(t, 3, countProviderSegments(seg("a", "b", "a")), "returning to a provider is a new segment")
}

func TestChainStartsInPlanPool(t *testing.T) {
	assert.False(t, ChainStartsInPlanPool(nil))
	assert.True(t, ChainStartsInPlanPool([]*router.RouteResult{poolAccount("pool", 1), paygRoute("payg")}))
	assert.False(t, ChainStartsInPlanPool([]*router.RouteResult{paygRoute("payg"), poolAccount("pool", 1)}))
	assert.False(t, ChainStartsInPlanPool([]*router.RouteResult{makeRoute("a")}))
}

func TestLastAttemptRoute_MatchesOnProviderAndAccount(t *testing.T) {
	a1, a2 := poolAccount("pool", 1), poolAccount("pool", 2)
	payg := paygRoute("payg")
	routes := []*router.RouteResult{a1, a2, payg}

	t.Run("the winner", func(t *testing.T) {
		assert.Same(t, a2, LastAttemptRoute(&FallbackResult{Route: a2}, routes))
	})
	t.Run("the last real failure, skips after it do not count", func(t *testing.T) {
		result := &FallbackResult{Attempts: []FallbackAttempt{
			{ProviderName: "pool", AccountID: 1, Skipped: true},
			{ProviderName: "pool", AccountID: 2, Error: errWindowExhausted},
			{ProviderName: "payg", Error: errors.New("circuit breaker open, skipping provider: payg"), Skipped: true},
		}}
		assert.Same(t, a2, LastAttemptRoute(result, routes))
	})
	t.Run("only skips: the last one", func(t *testing.T) {
		result := &FallbackResult{Attempts: []FallbackAttempt{
			{ProviderName: "pool", AccountID: 1, Error: errors.New("cooling down"), Skipped: true},
			{ProviderName: "payg", Error: errors.New("circuit breaker open, skipping provider: payg"), Skipped: true},
		}}
		assert.Same(t, payg, LastAttemptRoute(result, routes))
	})
	t.Run("a refused overflow with every account skipped is the pool's failure", func(t *testing.T) {
		result := &FallbackResult{OverflowBlocked: true, Attempts: []FallbackAttempt{
			{ProviderName: "pool", AccountID: 1, Error: errors.New("cooling down"), Skipped: true},
			{ProviderName: "pool", AccountID: 2, Error: errors.New("cooling down"), Skipped: true},
			{ProviderName: "payg", Error: ErrOverflowBudgetExceeded, Skipped: true},
		}}
		assert.Same(t, a2, LastAttemptRoute(result, routes), "the pay-as-you-go candidate the gate turned away was never called")
	})
	t.Run("an attempt names no route of this chain", func(t *testing.T) {
		result := &FallbackResult{Attempts: []FallbackAttempt{{ProviderName: "ghost", Error: errors.New("x")}}}
		assert.Same(t, a1, LastAttemptRoute(result, routes), "falls back to the first candidate")
	})
	assert.Nil(t, LastAttemptRoute(&FallbackResult{}, nil))
}

func TestExpandFallbackRoutes_KeepsDistinctAccountsOfOneProvider(t *testing.T) {
	// The fallback model is an alias that resolves into the same pool: account
	// 1 is already in the chain, account 2 is a different credential and must
	// stay a candidate.
	resolver := &mockResolver{routes: map[string][]*router.RouteResult{
		"glm-5-alias": poolAccounts("pool", 1, 2),
	}}
	routes := []*router.RouteResult{poolAccount("pool", 1)}
	routes[0].FallbackModels = []string{"glm-5-alias"}

	got := ExpandFallbackRoutes(context.Background(), resolver, routes, 0)
	require.Len(t, got, 2)
	assert.Equal(t, int64(2), got[1].AccountID)
}
