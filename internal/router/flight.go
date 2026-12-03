package router

import (
	"context"
	"sync"
)

// flightGroup deduplicates concurrent lookups of one key: the first caller
// runs the lookup, the others wait and reuse its outcome. The M1 resolve
// probe (probeResolve) does the same for the mapping cache with request-
// cancellation semantics; this is the plain form for the auxiliary loads of
// the plan pool and the wildcard rules, whose outcome says nothing about the
// caller and must not be tied to it.
type flightGroup[T any] struct {
	mu    sync.Mutex
	calls map[string]*flight[T]
}

type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// do runs lookup for key at most once among concurrent callers. lookup runs
// detached from the callers' contexts — one caller hanging up must neither
// cancel a lookup others are waiting on nor publish a cancellation as its
// outcome — so it must impose a deadline of its own. A waiting caller whose
// context ends returns promptly with its own error.
func (g *flightGroup[T]) do(ctx context.Context, key string, lookup func(context.Context) (T, error)) (T, error) {
	g.mu.Lock()
	if f, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		case <-f.done:
			return f.val, f.err
		}
	}
	if g.calls == nil {
		g.calls = make(map[string]*flight[T])
	}
	f := &flight[T]{done: make(chan struct{})}
	g.calls[key] = f
	g.mu.Unlock()

	f.val, f.err = lookup(context.WithoutCancel(ctx))
	close(f.done)

	g.mu.Lock()
	if g.calls[key] == f {
		delete(g.calls, key)
	}
	g.mu.Unlock()
	return f.val, f.err
}
