package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// Pool-aware fallback loop (docs/design/coding-token-plan-pool.md §8.4).
//
// A chain that contains plan-pool account routes runs this loop instead of
// the legacy one. The differences are all about accounts:
//
//   - a skipped candidate (circuit open, cooling down, locally exhausted,
//     switch budget spent) is recorded and costs nothing — no attempt slot,
//     no time slice;
//   - switching to the next account of the same pool is free, up to the
//     pool's switch cap, so a pool never eats the retry budget the
//     pay-as-you-go overflow behind it needs;
//   - the time budget is split per provider segment, not per candidate:
//     five accounts must not consume five slices before the overflow gets
//     its turn;
//   - the budget gate is consulted once, right before the first pay-as-you-go
//     candidate (OverflowGate);
//   - the health gate covers the account's own circuit next to the
//     provider's.
//
// Step order inside the loop is fixed: gate → budget → skip decision →
// health gate → attempt. IsHealthyModel is not a pure read — on an expired
// circuit it claims the single-flight probe lease, and the only thing that
// releases it is the attempt's deferred releaseProbe. Any decision that can
// skip a candidate therefore comes BEFORE the health gate, and a gate that
// claimed a lease on one key and then fails on the other releases it itself
// (gateAllows).

// chainHasPool reports whether any candidate is a plan-pool account route.
func chainHasPool(routes []*router.RouteResult) bool {
	for _, r := range routes {
		if r != nil && r.IsPlanPool {
			return true
		}
	}
	return false
}

// ── probe leases and success ──

// releaseProbe releases the half-open probe lease on every key the gate may
// have claimed for this route. Called unconditionally after an attempt
// (success, failure, cancellation, panic) so a lease never outlives it.
func (e *FallbackEngine) releaseProbe(route *router.RouteResult) {
	if e.health == nil {
		return
	}
	e.health.ClearProbe(route.Provider.Name(), route.ProviderModel)
	if route.AccountID > 0 {
		e.health.ClearProbe(route.HealthKey(), route.ProviderModel)
	}
}

// gateAllows is the health gate. It reports whether the route may be
// attempted and, when not, the circuit key that blocked it. A pool account
// has two circuits: the provider's (endpoint down) and its own (quota
// window, credential). Both must allow the attempt.
func (e *FallbackEngine) gateAllows(route *router.RouteResult) (bool, string) {
	if e.health == nil {
		return true, ""
	}
	name, model := route.Provider.Name(), route.ProviderModel
	if !e.health.IsHealthyModel(name, model) {
		return false, name
	}
	if route.AccountID == 0 {
		return true, ""
	}
	key := route.HealthKey()
	if e.health.IsHealthyModel(key, model) {
		return true, ""
	}
	// The provider check above may have claimed an expired provider circuit's
	// lease, and no attempt will follow to release it.
	e.health.ClearProbe(name, model)
	return false, key
}

// recordSuccess closes the circuits a successful attempt proves healthy —
// the provider's and, on an account route, the account's (the half-open probe
// outcome). An account that was out of rotation when the pool was expanded
// and just served a request has recovered: its shared cooldown is lifted too.
func (e *FallbackEngine) recordSuccess(ctx context.Context, route *router.RouteResult) {
	if e.health != nil {
		name, model := route.Provider.Name(), route.ProviderModel
		e.health.RecordSuccessModel(name, model)
		if route.AccountID > 0 {
			e.health.RecordSuccessModel(route.HealthKey(), model)
		}
	}
	if route.AccountID == 0 {
		return
	}
	if route.AccountState == router.AccountCooledDown || route.AccountState == router.AccountHalfOpen {
		if rt := PlanPool(); rt != nil {
			rt.Cooldowns.ClearAsync(ctx, route.AccountID)
		}
	}
}

// ── attempt budget ──

type attemptCost int8

const (
	costStop   attemptCost = iota // no provider slot left: the chain ends here
	costSkip                      // the pool's switch cap is spent: skip, keep going
	costCross                     // entering a provider: costs a provider slot
	costSwitch                    // next account of the same pool: costs a switch
)

// poolAttemptBudget prices each real attempt of a pool chain. Entering a
// provider costs a slot — MaxRetries+1 of them when the mapping caps
// retries, one per provider otherwise. A further account of the pool just
// entered costs a switch instead, so a wide pool cannot use up the slots the
// overflow behind it needs. Skipped candidates cost nothing and change
// nothing.
type poolAttemptBudget struct {
	crossLeft    int
	switchesLeft int
	lastProvider string
	lastAccount  int64
	attempted    bool
}

func newPoolAttemptBudget(routes []*router.RouteResult, maxRetries int) *poolAttemptBudget {
	b := &poolAttemptBudget{crossLeft: countProviderSegments(routes)}
	if maxRetries > 0 && maxRetries+1 < b.crossLeft {
		b.crossLeft = maxRetries + 1
	}
	return b
}

// countProviderSegments counts the maximal runs of consecutive routes of one
// provider — the unit the time budget and the provider slots are counted in.
func countProviderSegments(routes []*router.RouteResult) int {
	n := 0
	for i, r := range routes {
		if i == 0 || r.Provider.Name() != routes[i-1].Provider.Name() {
			n++
		}
	}
	return n
}

func (b *poolAttemptBudget) classify(route *router.RouteResult) attemptCost {
	name := route.Provider.Name()
	if !b.attempted || name != b.lastProvider {
		if b.crossLeft <= 0 {
			return costStop
		}
		return costCross
	}
	// Same provider as the last real attempt: another account of the pool is
	// a switch; anything else (a second model of the provider) is a full
	// attempt.
	if route.IsPlanPool && route.AccountID != b.lastAccount && b.lastAccount != 0 {
		if b.switchesLeft <= 0 {
			return costSkip
		}
		return costSwitch
	}
	if b.crossLeft <= 0 {
		return costStop
	}
	return costCross
}

func (b *poolAttemptBudget) charge(route *router.RouteResult, cost attemptCost) {
	if cost == costCross {
		b.crossLeft--
		// The resolver sets the cap to min(enabled accounts, default); a
		// route built elsewhere without one still gets the default rather
		// than a pool that cannot switch at all.
		b.switchesLeft = route.PoolMaxSwitches
		if b.switchesLeft <= 0 {
			b.switchesLeft = provider.DefaultPoolMaxSwitches
		}
	} else {
		b.switchesLeft--
	}
	b.lastProvider, b.lastAccount, b.attempted = route.Provider.Name(), route.AccountID, true
}

// ── what the loops carry ──

type poolLoopState struct {
	ctx                  context.Context
	budget               *poolAttemptBudget
	totalSegments        int
	startedInPool        bool
	originPoolProviderID int64
	overflowOpened       bool
	realAttempts         int
	// Time slice of the provider segment currently open: segment is the index
	// of the route that opened it, -1 = none.
	segment       int
	segmentCtx    context.Context
	segmentCancel context.CancelFunc
}

// originPlanPoolProviderID returns the provider ID of the first plan-pool
// candidate when a chain starts in a plan pool (0 if the chain does not start
// in a pool or the route carries no ProviderRow).
func originPlanPoolProviderID(routes []*router.RouteResult) int64 {
	for _, r := range routes {
		if r == nil {
			continue
		}
		if r.IsPlanPool && r.ProviderRow != nil {
			return r.ProviderRow.ID
		}
		return 0
	}
	return 0
}

func newPoolLoopState(ctx context.Context, routes []*router.RouteResult, maxRetries int) *poolLoopState {
	return &poolLoopState{
		ctx:                  ctx,
		budget:               newPoolAttemptBudget(routes, maxRetries),
		totalSegments:        countProviderSegments(routes),
		startedInPool:        ChainStartsInPlanPool(routes),
		originPoolProviderID: originPlanPoolProviderID(routes),
		segment:              -1,
	}
}

func (st *poolLoopState) closeSegment() {
	if st.segmentCancel != nil {
		st.segmentCancel()
		st.segmentCancel = nil
	}
}

// sliceFor returns the time slice of the provider segment that routes[i]
// belongs to, opening it on the segment's first real attempt. The slice is
// the remaining time divided by the segments not started yet, capped by the
// per-attempt timeout; every account of the segment shares it.
func (st *poolLoopState) sliceFor(routes []*router.RouteResult, i int) context.Context {
	if st.segment >= 0 && routes[i].Provider.Name() == routes[st.segment].Provider.Name() {
		return st.segmentCtx
	}
	st.closeSegment()
	st.segment = i
	st.segmentCtx, st.segmentCancel = perProviderCtx(st.ctx, countProviderSegments(routes[:i+1])-1, st.totalSegments)
	return st.segmentCtx
}

// attemptFlag is the legacy "attempt index" the attempt functions read: 0
// for the chain's first real attempt, 1 afterwards (marks debug captures of
// the call as a fallback).
func (st *poolLoopState) attemptFlag() int {
	if st.realAttempts == 0 {
		return 0
	}
	return 1
}

// fail closes a failed execution. The request counts as an overflow once the
// gate let it past the pool, whether or not the pay-as-you-go call succeeded:
// the plan attempts were made and the budget was reserved.
func (st *poolLoopState) fail(result *FallbackResult, err error) {
	result.FinalError = err
	result.PlanOverflow = st.overflowOpened
	if result.PlanOverflow {
		result.PlanOverflowFromProviderID = st.originPoolProviderID
	}
}

type poolStep int8

const (
	stepAttempt  poolStep = iota // gate, budget and skips all passed: attempt it
	stepContinue                 // skipped and recorded: move on to the next candidate
	stepStop                     // the chain ends here
)

// preparePoolStep runs everything that precedes a real attempt, in the fixed
// order gate → budget → skip decision → health gate, recording every skip
// on result. It is the only place outside the attempt functions that touches
// IsHealthyModel.
func (e *FallbackEngine) preparePoolStep(result *FallbackResult, routes []*router.RouteResult, i int, st *poolLoopState, lastErr *error) (poolStep, attemptCost) {
	route := routes[i]

	// ① Overflow gate, before anything can claim a probe lease.
	if st.startedInPool && !route.IsPlanPool && !st.overflowOpened {
		if gate := OverflowGateFrom(st.ctx); gate != nil {
			if err := gate.BeforeOverflow(st.ctx, routes[i:]); err != nil {
				skipCandidate(result, route, overflowSkipReason(err), err)
				result.OverflowBlocked = true
				st.fail(result, err)
				return stepStop, costStop
			}
		}
		st.overflowOpened = true
	}

	// ② Budget: what would a real attempt on this route cost?
	cost := st.budget.classify(route)
	if cost == costStop {
		return stepStop, costStop
	}

	// ③ Skips decided on what is already known; they claim nothing.
	reason := poolSkipReason(route)
	if cost == costSkip {
		reason = "switch_budget"
	}
	var skipErr error
	if reason != "" {
		skipErr = poolSkipError(route, reason)
	} else if allowed, key := e.gateAllows(route); !allowed {
		// ④ Health gate: the last check before the attempt.
		reason, skipErr = "circuit_open", circuitSkipError(e.health, key, route.ProviderModel)
	}
	if reason != "" {
		skipCandidate(result, route, reason, skipErr)
		// The skip explains itself in the attempt trail. Once a real attempt
		// failed, the chain's error stays that upstream verdict: the client is
		// told the pool is out of quota (its 429), not that a budget ran out.
		if st.realAttempts == 0 {
			*lastErr = skipErr
		}
		poolSkippedLog(route, reason, skipErr)
		return stepContinue, cost
	}
	return stepAttempt, cost
}

// skipCandidate records a candidate that was not attempted, and why.
func skipCandidate(result *FallbackResult, route *router.RouteResult, reason string, skipErr error) {
	result.Attempts = append(result.Attempts, FallbackAttempt{
		ProviderName:  route.Provider.Name(),
		ProviderModel: route.ProviderModel,
		ErrorType:     provider.ErrorServer,
		Error:         skipErr,
		Skipped:       true,
		SkippedReason: reason,
		AccountID:     route.AccountID,
		AccountName:   route.AccountName,
	})
}

func overflowSkipReason(err error) string {
	var ob *OverflowBlockedError
	if errors.As(err, &ob) {
		return ob.Type()
	}
	return "overflow_blocked"
}

// poolSkipReason names why the engine will not try an account route at all,
// from what the resolver already knew: "" when the route may be attempted.
func poolSkipReason(route *router.RouteResult) string {
	switch route.AccountState {
	case router.AccountHardLimited:
		return "hard_limited"
	case router.AccountCooledDown:
		return "cooling_down"
	}
	return ""
}

func poolSkipError(route *router.RouteResult, reason string) error {
	switch reason {
	case "switch_budget":
		return fmt.Errorf("plan pool switch budget exhausted, skipping account %d of provider %s", route.AccountID, route.Provider.Name())
	case "hard_limited":
		return fmt.Errorf("account %d of provider %s reached its local quota limit, skipping", route.AccountID, route.Provider.Name())
	case "cooling_down":
		return fmt.Errorf("account %d of provider %s is cooling down, skipping", route.AccountID, route.Provider.Name())
	}
	return fmt.Errorf("skipping account %d of provider %s", route.AccountID, route.Provider.Name())
}

// poolSkippedLog prints a skip. A routine one (an account parked by its own
// quota) is Debug — on a busy pool it happens on most requests; a circuit the
// breaker opened on failures stays a warning, as in the legacy loop.
func poolSkippedLog(route *router.RouteResult, reason string, skipErr error) {
	attrs := []any{
		"provider", route.Provider.Name(), "account_id", route.AccountID,
		"reason", reason, "detail", skipErr.Error(),
	}
	if reason == "circuit_open" {
		slog.Warn("skipping candidate due to circuit breaker", attrs...)
		return
	}
	slog.Debug("skipping plan-pool candidate", attrs...)
}

// recordPoolFailure records a failed real attempt (and its circuits) and
// reports whether the chain may go on.
func (e *FallbackEngine) recordPoolFailure(ctx context.Context, result *FallbackResult, route *router.RouteResult, classified ClassifiedError, latency int64, err error) bool {
	classified = typeAttemptFailure(ctx, classified, err)
	result.Attempts = append(result.Attempts, FallbackAttempt{
		ProviderName:   route.Provider.Name(),
		ProviderModel:  route.ProviderModel,
		ErrorType:      classified.ErrorType,
		Error:          err,
		LatencyMs:      latency,
		Persistent:     classified.Persistent,
		UpstreamStatus: upstreamStatusOf(err),
		AccountID:      route.AccountID,
		AccountName:    route.AccountName,
		QuotaClass:     string(classified.plan.Class),
	})
	// Empty ErrorType ⇒ the client cancelled: an unknown probe outcome,
	// nothing is recorded and the chain stops (a route that did not answer in
	// time is typed by typeAttemptFailure and reaches the branches below).
	if classified.ErrorType == "" {
		return false
	}
	// The upstream's verdict on the request is no account's fault either: a
	// verdict on the request itself stops the chain — the sibling accounts
	// of the pool would judge it the same way — and one on this model (a
	// prompt over its context window) moves it on, recording nothing.
	if classified.noHealthVerdict() {
		logNoHealthVerdict(route, classified, err)
		return classified.Failover
	}
	name, model := route.Provider.Name(), route.ProviderModel
	if classified.plan.Class != "" {
		// A plan failure belongs to the account, not to the provider its
		// sibling accounts share.
		e.recordPlanFailure(ctx, route, classified.plan, classified.ErrorType, err)
	} else if classified.Persistent {
		if e.health != nil {
			e.health.RecordPersistentFailure(name, model, classified.Scope, 0)
			e.health.RecordCause(name, model, string(classified.ErrorType), err.Error())
		}
	} else if e.health != nil {
		if classified.ErrorType == provider.ErrorRateLimit {
			e.health.RecordRateLimitFailure(name, model, retryAfterFrom(err))
		} else {
			e.health.RecordTransientFailure(name, model, retryAfterFrom(err))
		}
		e.health.RecordCause(name, model, string(classified.ErrorType), err.Error())
	}
	if classified.Persistent || classified.ProxyPage || shouldRetry(e.config.RetryOn, classified.ErrorType) {
		slog.Warn("retryable error, trying next candidate",
			"provider", name,
			"account_id", route.AccountID,
			"error_type", string(classified.ErrorType),
			"quota_class", string(classified.plan.Class),
			"persistent", classified.Persistent,
			"scope", classified.Scope,
			"rule_id", classified.RuleID)
		return true
	}
	slog.Warn("non-retryable error, stopping fallback",
		"provider", name,
		"account_id", route.AccountID,
		"error_type", string(classified.ErrorType),
		"persistent", classified.Persistent,
		"error", err)
	return false
}

// recordPoolSuccess records the successful attempt and finishes the result.
func recordPoolSuccess(result *FallbackResult, route *router.RouteResult, latency int64, st *poolLoopState) {
	result.Attempts = append(result.Attempts, FallbackAttempt{
		ProviderName:  route.Provider.Name(),
		ProviderModel: route.ProviderModel,
		LatencyMs:     latency,
		Success:       true,
		AccountID:     route.AccountID,
		AccountName:   route.AccountName,
	})
	result.Route = route
	result.FallbackCount = st.realAttempts - 1
	result.PlanOverflow = st.startedInPool && !route.IsPlanPool
	if result.PlanOverflow {
		result.PlanOverflowFromProviderID = st.originPoolProviderID
	}
}

// poolWaitBeforeNext applies the mapping's retry delay, but only when the
// next candidate is another provider: an in-pool account switch must stay
// transparent to the client.
func poolWaitBeforeNext(ctx context.Context, cfg router.FallbackConfig, routes []*router.RouteResult, i int, name string) error {
	if cfg.RetryDelayMs <= 0 || i+1 >= len(routes) || routes[i+1].Provider.Name() == name {
		return nil
	}
	timer := time.NewTimer(time.Duration(cfg.RetryDelayMs) * time.Millisecond)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
	}
	return nil
}

// ── the loops ──

// executeNonStreamPool is ExecuteNonStream for chains with plan-pool
// accounts (see the file comment for what differs).
func (e *FallbackEngine) executeNonStreamPool(
	ctx context.Context,
	routes []*router.RouteResult,
	callFn func(context.Context, *router.RouteResult) (any, error),
) *FallbackResult {
	result := &FallbackResult{}
	st := newPoolLoopState(ctx, routes, e.config.MaxRetries)
	defer st.closeSegment()
	var lastErr error

	for i := 0; i < len(routes); i++ {
		step, cost := e.preparePoolStep(result, routes, i, st, &lastErr)
		if step == stepStop {
			if result.FinalError == nil {
				st.fail(result, lastErr)
			}
			return result
		}
		if step == stepContinue {
			continue
		}
		route := routes[i]

		resp, classified, latency, err := e.attemptNonStream(st.sliceFor(routes, i), route, st.attemptFlag(), 1, callFn)
		st.budget.charge(route, cost)
		st.realAttempts++

		if err != nil {
			lastErr = err
			if !e.recordPoolFailure(ctx, result, route, classified, latency, err) {
				break
			}
			if werr := poolWaitBeforeNext(ctx, e.config, routes, i, route.Provider.Name()); werr != nil {
				st.fail(result, werr)
				return result
			}
			continue
		}
		result.Response = resp
		recordPoolSuccess(result, route, latency, st)
		return result
	}

	st.fail(result, lastErr)
	return result
}

// executeStreamPool is ExecuteStream for chains with plan-pool accounts. Only
// the connection phase runs here: once an account's SSE stream is up, there
// is no more fallback.
func (e *FallbackEngine) executeStreamPool(
	ctx context.Context,
	routes []*router.RouteResult,
	connectFn func(context.Context, *router.RouteResult) (<-chan domain.SSEChunk, error),
) *FallbackResult {
	result := &FallbackResult{}
	st := newPoolLoopState(ctx, routes, e.config.MaxRetries)
	var lastErr error

	for i := 0; i < len(routes); i++ {
		step, cost := e.preparePoolStep(result, routes, i, st, &lastErr)
		if step == stepStop {
			if result.FinalError == nil {
				st.fail(result, lastErr)
			}
			return result
		}
		if step == stepContinue {
			continue
		}
		route := routes[i]

		// No time slice here, unlike executeNonStreamPool: this loop returns as
		// soon as the stream is up, and the slice it opened would be cancelled
		// on the way out — cutting the live response body mid-flight. The stream
		// derives from the request ctx instead, as in ExecuteStream, and the
		// handshake is bounded by the transport's ResponseHeaderTimeout.
		ch, cancelStream, classified, err := e.attemptStream(st.ctx, route, st.attemptFlag(), 1, connectFn)
		st.budget.charge(route, cost)
		st.realAttempts++

		if err != nil {
			lastErr = err
			if !e.recordPoolFailure(ctx, result, route, classified, 0, err) {
				break
			}
			if werr := poolWaitBeforeNext(ctx, e.config, routes, i, route.Provider.Name()); werr != nil {
				st.fail(result, werr)
				return result
			}
			continue
		}
		result.StreamCh = ch
		result.CancelStream = cancelStream
		recordPoolSuccess(result, route, 0, st)
		return result
	}

	st.fail(result, lastErr)
	return result
}
