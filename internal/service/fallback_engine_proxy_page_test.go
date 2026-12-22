package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proxyPage is the page something in front of an upstream answers instead of
// the upstream's JSON — a WAF's block notice, nginx's "too large".
func proxyPage(status int) *provider.ProviderError {
	return provider.ErrorFromResponse(status, []byte("<html><body><h1>Request blocked by a proxy</h1></body></html>"), nil)
}

func verdictEngine(threshold int) (*FallbackEngine, *provider.HealthTracker) {
	health := provider.NewHealthTrackerWithConfig(threshold, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
	return engine, health
}

// A page from a proxy on any status that would read as the API's verdict on
// the request is no verdict: it counts like a transient failure, never as a
// one-strike circuit, and the chain moves on to the node not behind that
// proxy. The 413, 415 and 422 pages were left out: typed as the request's
// fault, they stopped the chain and counted — nginx's "413 Request Entity Too
// Large" in front of a self-hosted engine kept a multi-image prompt from the
// cloud node behind it.
func TestRequestVerdict_AProxyPageOnEveryVerdictStatus(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity} {
		status := status
		t.Run(http.StatusText(status), func(t *testing.T) {
			page := proxyPage(status)
			verdict := NewErrorClassifier(stubLoader{}, time.Hour).Classify("openai_compatible", page)
			assert.True(t, verdict.ProxyPage, "a page, not a verdict")
			assert.False(t, verdict.Persistent)
			assert.False(t, verdict.RequestRejection)

			engine, health := verdictEngine(3)
			routes := []*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")}
			calls := map[string]int{}
			res := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
				calls[route.Provider.Name()]++
				if route.Provider.Name() == "a" {
					return nil, page
				}
				return "ok", nil
			})
			require.NoError(t, res.FinalError)
			assert.Equal(t, "b", res.Route.Provider.Name(), "the node behind the proxy is not the only one that can serve the request")
			assert.Equal(t, map[string]int{"a": 1, "b": 1}, calls)
			assert.Equal(t, provider.CircuitClosed, health.CircuitState("a", "test-model"), "a page counts, and one count opens nothing")
		})
	}
}

// The same page on a plan-pool account said nothing about the plan either —
// but the plan's own reading ran anyway: a 403 page was "model scoped", one
// that happens to say "unauthorized" parked the account, and since the chain
// moved on to each sibling in turn, one client's request took every account
// of the pool out for half an hour.
func TestRequestVerdict_AProxyPageIsNoPlanVerdict(t *testing.T) {
	for _, tc := range []struct {
		name string
		page *provider.ProviderError
	}{
		{"a 403 page", proxyPage(http.StatusForbidden)},
		{"a 403 page that says unauthorized", provider.ErrorFromResponse(http.StatusForbidden, []byte("<html><body><h1>403 Unauthorized Access</h1><p>Request blocked by WAF</p></body></html>"), nil)},
		{"a 400 page that says rate limit", provider.ErrorFromResponse(http.StatusBadRequest, []byte("<html><body><h1>400 Bad Request</h1><p>rate limit reached, slow down</p></body></html>"), nil)},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			persister := planRuntime()
			t.Cleanup(func() { SetPlanPoolRuntime(nil) })

			engine := NewFallbackEngine(provider.NewHealthTrackerWithConfig(10, time.Minute), router.FallbackConfig{})
			engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
			routes := poolAccounts("pool", 1, 2, 3)
			calls := &recordingCalls{}
			res := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
				calls.note(route)
				return nil, tc.page
			})
			require.ErrorIs(t, res.FinalError, tc.page, "no account could serve: the page is what is left")
			assert.Equal(t, []string{"pool#1", "pool#2", "pool#3"}, calls.called, "each sibling is asked in turn")
			for i, a := range res.Attempts {
				assert.Empty(t, a.QuotaClass, "attempt %d filed no plan verdict: %+v", i, a)
				assert.False(t, a.Persistent, "attempt %d", i)
			}
			for id := int64(1); id <= 3; id++ {
				assert.Equal(t, provider.CircuitClosed, healthState(engine, provider.AccountHealthKey("pool", id)), "account %d keeps its circuit closed", id)
			}
			assert.Empty(t, persister.snapshot(), "no account was parked")

			// The route the passthrough loop refused by hand reads the same.
			engine.RecordRefusal(context.Background(), routes[0], tc.page)
			assert.Empty(t, persister.snapshot())
			assert.Equal(t, provider.CircuitClosed, healthState(engine, provider.AccountHealthKey("pool", 1)))
		})
	}
}

func healthState(engine *FallbackEngine, key string) provider.CircuitState {
	return engine.health.CircuitState(key, "glm-5")
}

// A route skipped for its circuit says nothing the client can act on. Once a
// route has really answered, its answer is the one to give: a prompt an
// earlier node found too long used to turn into "circuit breaker open" — a
// 502 — when the node behind it was skipped, and an agent client no longer
// knew to compact.
func TestRequestVerdict_ASkippedRouteDoesNotHideTheVerdict(t *testing.T) {
	tooLong := provider.ErrorFromResponse(http.StatusBadRequest, []byte(`{"error":{"message":"prompt is too long: 213456 tokens > 200000 maximum","type":"invalid_request_error","param":"messages"}}`), nil)
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			engine, health := verdictEngine(3)
			health.RecordPersistentFailure("b", "test-model", "account", time.Hour)
			require.Equal(t, provider.CircuitOpen, health.CircuitState("b", "test-model"))
			routes := []*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")}

			var err error
			if stream {
				res := engine.ExecuteStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
					return nil, tooLong
				})
				err = res.FinalError
			} else {
				res := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
					return nil, tooLong
				})
				err = res.FinalError
			}
			require.ErrorIs(t, err, tooLong, "the client is told what the node that answered said")
		})
	}
}

// With nothing but skipped routes the skip is still what is reported.
func TestRequestVerdict_OnlySkippedRoutesReportTheSkip(t *testing.T) {
	engine, health := verdictEngine(3)
	health.RecordPersistentFailure("a", "test-model", "account", time.Hour)
	health.RecordPersistentFailure("b", "test-model", "account", time.Hour)
	res := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")}, func(_ context.Context, route *router.RouteResult) (any, error) {
		t.Fatalf("route %s has its circuit open and must not be asked", route.Provider.Name())
		return nil, nil
	})
	require.Error(t, res.FinalError)
	assert.Contains(t, res.FinalError.Error(), "circuit breaker open")
}

// The upstream's verdict on the request itself is not a dispatch that went
// wrong, so it is not counted in the route's error rate either. Counted, a
// handful of one client's malformed requests was enough to de-weight the route
// for everybody — and a prompt too long for every node it walked added one to
// each.
func TestRequestVerdict_AClientVerdictIsNotAnErrorRate(t *testing.T) {
	rdb, _ := newGuardTestRedis(t)
	ctx := context.Background()
	health := provider.NewHealthTracker()
	const name, model = "zhipu", "glm-5.2"

	for i := 0; i < 3; i++ {
		RecordDispatchOutcome(ctx, rdb, name, model, nil)
	}
	verdict := provider.ErrorFromResponse(http.StatusBadRequest, []byte(`{"error":{"message":"Invalid value for 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`), nil)
	for i := 0; i < 3; i++ {
		RecordDispatchOutcome(ctx, rdb, name, model, verdict)
	}
	assert.Equal(t, 1.0, HealthScore(ctx, rdb, health, name, model), "the client's requests weigh nothing against the route")

	RecordDispatchOutcome(ctx, rdb, name, model, provider.ErrorFromResponse(http.StatusInternalServerError, []byte(`{"error":{"message":"boom"}}`), nil))
	assert.Equal(t, 0.5, HealthScore(ctx, rdb, health, name, model), "a dispatch that did go wrong still does: one of four")
}

// A missing model spelled in plain text is still a missing model: it must not
// read as a proxy's page, which only counts.
func TestClassify_PlainTextMissingModelIsNotAProxyPage(t *testing.T) {
	plain := provider.ErrorFromResponse(http.StatusBadRequest, []byte("model not found: glm-x"), nil)
	verdict := NewErrorClassifier(stubLoader{}, time.Hour).Classify("openai_compatible", plain)
	assert.False(t, verdict.ProxyPage)
	assert.True(t, verdict.Persistent, "a fact about this route")
	assert.Equal(t, "model", verdict.Scope)
}
