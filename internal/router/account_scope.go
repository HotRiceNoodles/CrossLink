package router

import (
	"context"

	"github.com/crosslink/internal/model"
)

// Caller scope: who is behind a request, for the plan pool's directed
// allocations (migration 000140). The gateway's attribution middleware reads
// it off the API key once and puts it on the request context; the pool then
// prefers the accounts allocated to that organization, team or project.
// A request without a scope (the playground, a test probe) matches nothing.

type callerScopeCtxKey struct{}

// ContextWithCallerScope returns ctx carrying the caller's scope.
func ContextWithCallerScope(ctx context.Context, scope model.CallerScope) context.Context {
	return context.WithValue(ctx, callerScopeCtxKey{}, scope)
}

// CallerScopeFrom returns the scope on ctx, or the zero scope.
func CallerScopeFrom(ctx context.Context) model.CallerScope {
	if ctx == nil {
		return model.CallerScope{}
	}
	if s, ok := ctx.Value(callerScopeCtxKey{}).(model.CallerScope); ok {
		return s
	}
	return model.CallerScope{}
}
