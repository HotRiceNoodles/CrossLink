package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// Plan-pool settlement (docs/design/coding-token-plan-pool.md §8.5): what is
// recorded about the ACCOUNT that served a request, once its usage is known.
// Nothing here is on the client's path: every write is detached from the
// request, and the pool degrades to "upstream errors alone" when any of them
// is missing.

// PlanPoolToucher stamps an account's last-used time. Implemented by
// repository.ProviderAccountRepo.
type PlanPoolToucher interface {
	TouchLastUsed(ctx context.Context, id int64, at time.Time) error
}

// touchGap is how often a busy account's row is stamped. last_used_at feeds
// an admin display ("used 3 minutes ago"), not routing: a write per request
// would put a DB update on the pool's hot path for a minute-precision field.
const touchGap = 5 * time.Minute

const settleWriteTimeout = 5 * time.Second

// touchThrottle is the last stamp time per account (unix nanoseconds). It
// grows with the accounts that ever served traffic — bounded by the pool —
// and belongs to the runtime, so a rewired runtime starts clean.
type touchThrottle struct{ last sync.Map }

// due reports whether account id is due for a stamp, recording that it is
// stamped now when it is.
func (t *touchThrottle) due(id int64, now time.Time) bool {
	if last, ok := t.last.Load(id); ok && now.UnixNano()-last.(int64) < int64(touchGap) {
		return false
	}
	t.last.Store(id, now.UnixNano())
	return true
}

// SettlePlanAccount records one served request against the account that
// served it: the local quota windows (one request, its tokens), the share of
// the directed allocation it was served under (000140), the KV-cache
// affinity binding (so the session's next request lands on the same account),
// and the throttled last-used stamp. A no-op for routes without an account —
// callers hand it the winning route unconditionally.
//
// tokens is the request's total usage; 0 when the upstream reported none (the
// request still counts against request-based windows).
func SettlePlanAccount(ctx context.Context, route *router.RouteResult, tokens int) {
	if route == nil || route.AccountID <= 0 {
		return
	}
	rt := PlanPool()
	if rt == nil {
		return
	}
	detached := context.WithoutCancel(ctx)
	alloc := route.Allocation
	if rt.Quota != nil || (alloc != nil && rt.Allocations != nil) {
		id, n := route.AccountID, int64(tokens)
		go func() {
			wctx, cancel := context.WithTimeout(detached, settleWriteTimeout)
			defer cancel()
			if rt.Quota != nil {
				if err := rt.Quota.Record(wctx, id, 1, n); err != nil && wctx.Err() == nil {
					slog.Warn("plan pool: quota not recorded", "account_id", id, "error", err)
				}
			}
			if alloc != nil && rt.Allocations != nil {
				key := router.AllocationKey{AccountID: id, Scope: alloc.Scope, TargetID: alloc.TargetID}
				if err := rt.Allocations.Record(wctx, key, 1, n); err != nil && wctx.Err() == nil {
					slog.Warn("plan pool: allocation usage not recorded", "account_id", id, "error", err)
				}
			}
		}()
	}
	if key := router.AffinityKeyFrom(ctx); key != "" && rt.Affinity != nil {
		rt.Affinity.BindAsync(detached, route.ProviderRow.ID, key, route.AccountID, affinityTTL(route))
	}
	touchAccount(detached, rt, route.AccountID)
}

func affinityTTL(route *router.RouteResult) time.Duration {
	if route.PlanConfig != nil && route.PlanConfig.AffinityTTL > 0 {
		return route.PlanConfig.AffinityTTL
	}
	return provider.DefaultAffinityTTL
}

func touchAccount(ctx context.Context, rt *PlanPoolRuntime, id int64) {
	if rt.Touch == nil {
		return
	}
	now := time.Now()
	if !rt.touched.due(id, now) {
		return
	}
	at := now.UTC()
	go func() {
		wctx, cancel := context.WithTimeout(ctx, settleWriteTimeout)
		defer cancel()
		if err := rt.Touch.TouchLastUsed(wctx, id, at); err != nil && wctx.Err() == nil {
			slog.Debug("plan pool: last-used stamp not written", "account_id", id, "error", err)
		}
	}()
}
