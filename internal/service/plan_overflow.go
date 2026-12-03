package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/crosslink/internal/router"
)

// Overflow gate (docs/design/coding-token-plan-pool.md §8.4.2).
//
// A request that starts in a plan pool is not budget-reserved at admission:
// the plan is prepaid, so reserving the pay-as-you-go ceiling up front would
// refuse requests the pool can serve for free. The budget check moves to the
// moment the request actually overflows — the engine is about to try its
// first non-plan candidate — and is then an ordinary single reservation
// under the request's own id, so settlement, calibration and the reaper see
// the one leg they already know.

var (
	// ErrOverflowBudgetExceeded: the overflow would push a budget scope past
	// its limit. The request may have consumed plan attempts already.
	ErrOverflowBudgetExceeded = errors.New("pay-as-you-go overflow would exceed the budget")
	// ErrOverflowEnforcementUnavailable: the budget counters could not be
	// reserved atomically. Fail-closed, like the admission-time variant.
	ErrOverflowEnforcementUnavailable = errors.New("pay-as-you-go overflow refused: budget enforcement unavailable")
)

// OverflowBlockedError is the gate's refusal. It rides FallbackResult.FinalError
// to the handler, which maps it to a typed 429 / 503.
type OverflowBlockedError struct {
	Scope string // the budget scope that would be exceeded; "" when unknown
	Err   error  // ErrOverflowBudgetExceeded or ErrOverflowEnforcementUnavailable
}

func (e *OverflowBlockedError) Error() string {
	if e.Scope != "" {
		return fmt.Sprintf("%s (%s)", e.Err.Error(), e.Scope)
	}
	return e.Err.Error()
}

func (e *OverflowBlockedError) Unwrap() error { return e.Err }

// HTTPStatus is the client-facing status: 429 for a budget verdict, 503 for
// an enforcement outage (a quota verdict would misreport downtime).
func (e *OverflowBlockedError) HTTPStatus() int {
	if errors.Is(e.Err, ErrOverflowEnforcementUnavailable) {
		return http.StatusServiceUnavailable
	}
	return http.StatusTooManyRequests
}

// Type is the error.type of the client-facing body.
func (e *OverflowBlockedError) Type() string {
	if errors.Is(e.Err, ErrOverflowEnforcementUnavailable) {
		return "budget_enforcement_unavailable"
	}
	return "overflow_budget_exceeded"
}

// ClientMessage is the client-facing message.
func (e *OverflowBlockedError) ClientMessage() string {
	if errors.Is(e.Err, ErrOverflowEnforcementUnavailable) {
		return "plan pool exhausted and pay-as-you-go overflow could not be budget-checked; request rejected rather than admitted without an atomic reservation"
	}
	return "plan pool exhausted and pay-as-you-go overflow would exceed the budget"
}

// OverflowGate is consulted once per execution, right before the first
// non-plan candidate would be attempted. remaining holds the candidates not
// attempted yet, starting with that first non-plan one. A non-nil error
// stops the chain: no pay-as-you-go call is made without the gate's consent.
type OverflowGate interface {
	BeforeOverflow(ctx context.Context, remaining []*router.RouteResult) error
}

// OverflowGateFunc adapts a function to OverflowGate.
type OverflowGateFunc func(ctx context.Context, remaining []*router.RouteResult) error

func (f OverflowGateFunc) BeforeOverflow(ctx context.Context, remaining []*router.RouteResult) error {
	return f(ctx, remaining)
}

type overflowGateCtxKey struct{}

// WithOverflowGate carries a gate to the engines serving ctx. The gate is
// read only on the request goroutine, inside the engine loop, so a closure
// over the request's gin.Context is safe.
func WithOverflowGate(ctx context.Context, gate OverflowGate) context.Context {
	if gate == nil {
		return ctx
	}
	return context.WithValue(ctx, overflowGateCtxKey{}, gate)
}

// OverflowGateFrom returns the gate carried by ctx, or nil.
func OverflowGateFrom(ctx context.Context) OverflowGate {
	gate, _ := ctx.Value(overflowGateCtxKey{}).(OverflowGate)
	return gate
}

// ChainStartsInPlanPool reports whether the first candidate is a plan-pool
// account route: such a chain defers its budget reservation to the overflow
// gate instead of reserving at admission.
func ChainStartsInPlanPool(routes []*router.RouteResult) bool {
	for _, r := range routes {
		if r != nil {
			return r.IsPlanPool
		}
	}
	return false
}
