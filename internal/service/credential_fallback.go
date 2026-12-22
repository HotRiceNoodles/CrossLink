package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// The previous key of a rotation (migration 000140). A rotated credential
// keeps the key it replaced for a grace window; when the upstream refuses the
// new key inside that window — a typo, a key the vendor has not activated
// yet — the same attempt is retried once with the previous one. The request
// succeeds, nothing is recorded against the provider's health, and the stamp
// below tells the console that the new key is not accepted yet.

// prevKeyStampGap is how often "the previous key had to serve" is written to
// the row. It feeds a console display, not routing.
const prevKeyStampGap = 5 * time.Minute

// prevKeyThrottle is the last stamp time per credential (provider, account).
type prevKeyThrottle struct{ last sync.Map }

func (t *prevKeyThrottle) due(providerID, accountID int64, now time.Time) bool {
	key := [2]int64{providerID, accountID}
	if last, ok := t.last.Load(key); ok && now.UnixNano()-last.(int64) < int64(prevKeyStampGap) {
		return false
	}
	t.last.Store(key, now.UnixNano())
	return true
}

// withPreviousKey / withPreviousKeyStream wrap an attempt callback (the
// non-streaming call and the streaming connection) so that a refusal of the
// current key falls back to the key a rotation replaced. ctx is the request
// context: the stamp is written off it, detached, once the previous key has
// served.
func (e *FallbackEngine) withPreviousKey(ctx context.Context, callFn func(context.Context, *router.RouteResult) (any, error)) func(context.Context, *router.RouteResult) (any, error) {
	return withPreviousKeyRetry(e, ctx, callFn)
}

func (e *FallbackEngine) withPreviousKeyStream(ctx context.Context, connectFn func(context.Context, *router.RouteResult) (<-chan domain.SSEChunk, error)) func(context.Context, *router.RouteResult) (<-chan domain.SSEChunk, error) {
	return withPreviousKeyRetry(e, ctx, connectFn)
}

func withPreviousKeyRetry[T any](e *FallbackEngine, ctx context.Context, callFn func(context.Context, *router.RouteResult) (T, error)) func(context.Context, *router.RouteResult) (T, error) {
	var zero T
	return func(callCtx context.Context, route *router.RouteResult) (T, error) {
		resp, err := callFn(callCtx, route)
		if err == nil {
			return resp, nil
		}
		prevRoute := e.previousKeyRoute(route, err)
		if prevRoute == nil {
			return resp, err
		}
		slog.Warn("upstream refused the rotated key, retrying with the previous one",
			"provider", route.Provider.Name(), "account_id", route.AccountID)
		prevResp, prevErr := callFn(callCtx, prevRoute)
		if prevErr != nil {
			// Both refused: the credential is broken, and the error to act on
			// is the current key's.
			return zero, err
		}
		e.recordPreviousKeyUse(ctx, route)
		return prevResp, nil
	}
}

// previousKeyRoute returns the route to retry on — the same route carrying
// the previous key — when the error is the upstream refusing the credential
// and the previous key is still inside its grace window. nil = no retry.
func (e *FallbackEngine) previousKeyRoute(route *router.RouteResult, err error) *router.RouteResult {
	prev, ok := route.PreviousKey(time.Now())
	if !ok {
		return nil
	}
	if classified := e.classify(route, err); classified.ErrorType != provider.ErrorAuth || classified.ProxyPage {
		return nil // a page from a proxy says nothing about the credential
	}
	prevRoute := *route
	row := *route.ProviderRow
	row.APIKey = prev
	prevRoute.ProviderRow = &row
	return &prevRoute
}

// recordPreviousKeyUse stamps the credential whose previous key had to
// serve, at most once per gap.
func (e *FallbackEngine) recordPreviousKeyUse(ctx context.Context, route *router.RouteResult) {
	rt := PlanPool()
	if rt == nil || rt.PrevKeyStamper == nil || route.ProviderRow == nil {
		return
	}
	now := time.Now()
	if !rt.prevKeyStamps.due(route.ProviderRow.ID, route.AccountID, now) {
		return
	}
	providerID, accountID, at := route.ProviderRow.ID, route.AccountID, now.UTC()
	detached := context.WithoutCancel(ctx)
	go func() {
		wctx, cancel := context.WithTimeout(detached, settleWriteTimeout)
		defer cancel()
		if err := rt.PrevKeyStamper.StampPrevKeyUsed(wctx, providerID, accountID, at); err != nil && wctx.Err() == nil {
			slog.Debug("previous-key stamp not written", "provider_id", providerID, "account_id", accountID, "error", err)
		}
	}()
}
