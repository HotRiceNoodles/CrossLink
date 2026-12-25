package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upstream's verdict on the request itself (provider.RequestRejection) is
// neither held against the route nor passed on to the next node. With a
// classifier every 400 used to be persistent — one malformed request opened
// the model's circuit, and the next request was answered 503; without one it
// counted toward the account's.

var (
	clientRejection = provider.ErrorFromResponse(http.StatusBadRequest,
		[]byte(`{"error":{"message":"Invalid value for 'max_tokens': must be at least 16.","type":"invalid_request_error","param":"max_tokens"}}`), nil)
	unknownModel = provider.ErrorFromResponse(http.StatusNotFound,
		[]byte(`{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","code":"model_not_found"}}`), nil)
	// The same status, blaming the model: Zhipu's way of saying it does not
	// have it (2026-11-10, the chain that stopped dead on an unknown model).
	unknownModelAs400 = provider.ErrorFromResponse(http.StatusBadRequest,
		[]byte(`{"error":{"code":"2013","message":"invalid params, unknown model 'x' (2013)"}}`), nil)
)

// newJudgingEngine builds an engine whose circuits open on a single counted
// failure, so a rejection that is recorded anywhere shows at once.
func newJudgingEngine(classified bool) (*FallbackEngine, *provider.HealthTracker) {
	health := provider.NewHealthTrackerWithConfig(1, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	if classified {
		engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
	}
	return engine, health
}

// drive runs one request over a two-node chain. a answers each call with
// answer("a") while refusing is set, b always succeeds.
type twoNodeChain struct {
	engine   *FallbackEngine
	health   *provider.HealthTracker
	routes   []*router.RouteResult
	calls    map[string]int
	refusing bool
	answer   func(node string) error
}

func (ch *twoNodeChain) run(stream bool) (*FallbackResult, error) {
	if stream {
		res := ch.engine.ExecuteStream(context.Background(), ch.routes, func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
			ch.calls[route.Provider.Name()]++
			if ch.refusing {
				if err := ch.answer(route.Provider.Name()); err != nil {
					return nil, err
				}
			}
			// A stream with one frame: connected is only served once the first
			// frame is in (see awaitFirstFrame).
			c := make(chan domain.SSEChunk, 1)
			c <- domain.SSEChunk{Done: true}
			close(c)
			return c, nil
		})
		return res, res.FinalError
	}
	res := ch.engine.ExecuteNonStream(context.Background(), ch.routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		ch.calls[route.Provider.Name()]++
		if ch.refusing {
			if err := ch.answer(route.Provider.Name()); err != nil {
				return nil, err
			}
		}
		return "ok", nil
	})
	return res, res.FinalError
}

func newTwoNodeChain(t *testing.T, classified bool, answer func(node string) error) *twoNodeChain {
	t.Helper()
	engine, health := newJudgingEngine(classified)
	return &twoNodeChain{
		engine:   engine,
		health:   health,
		routes:   []*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")},
		calls:    map[string]int{},
		refusing: true,
		answer:   answer,
	}
}

// The client's malformed request ends the chain where it was refused: one
// attempt, nothing recorded, and the next request served as before.
func TestRequestRejection_StopsTheChainAndRecordsNothing(t *testing.T) {
	onlyA := func(node string) error {
		if node == "a" {
			return clientRejection
		}
		return nil
	}
	for _, classified := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			name := "non-stream"
			if stream {
				name = "stream"
			}
			if classified {
				name += "/with classifier"
			} else {
				name += "/without classifier"
			}
			t.Run(name, func(t *testing.T) {
				ch := newTwoNodeChain(t, classified, onlyA)
				for i := 0; i < 3; i++ {
					res, err := ch.run(stream)
					require.ErrorIs(t, err, clientRejection)
					require.Len(t, res.Attempts, 1)
					assert.False(t, res.Attempts[0].Persistent)
				}
				assert.Equal(t, map[string]int{"a": 3}, ch.calls, "the next node is never asked")
				assert.Equal(t, provider.CircuitClosed, ch.health.CircuitState("a", "test-model"), "nothing is held against the route")

				// The client fixes its request: the same node serves it.
				ch.refusing = false
				res, err := ch.run(stream)
				require.NoError(t, err)
				assert.Equal(t, "a", res.Route.Provider.Name())
				assert.Equal(t, 0, res.FallbackCount)
			})
		}
	}
}

// The other side of the line: the same 400 that blames the model is the
// route's fault, and the chain still moves on to a node that has the model.
func TestRequestRejection_ModelBlameStillFailsOver(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			ch := newTwoNodeChain(t, true, func(node string) error {
				if node == "a" {
					return unknownModelAs400
				}
				return nil
			})
			res, err := ch.run(stream)
			require.NoError(t, err)
			assert.Equal(t, "b", res.Route.Provider.Name())
			assert.Equal(t, map[string]int{"a": 1, "b": 1}, ch.calls)
			require.Len(t, res.Attempts, 2)
			assert.True(t, res.Attempts[0].Persistent, "the route is the one that failed")
			assert.Equal(t, provider.CircuitOpen, ch.health.CircuitState("a", "test-model"))
		})
	}
}

// A dispatch the caller drove itself (the raw passthrough) reports its
// refusals through RecordRefusal: a verdict on the request leaves the route
// alone there too.
func TestRecordRefusal_RequestRejectionLeavesTheRouteHealthy(t *testing.T) {
	engine, health := newJudgingEngine(true)
	route := makeRouteTyped("a", "openai_compatible")
	for i := 0; i < 3; i++ {
		engine.RecordRefusal(context.Background(), route, clientRejection)
	}
	assert.Equal(t, provider.CircuitClosed, health.CircuitState("a", "test-model"))
	engine.RecordRefusal(context.Background(), route, unknownModel)
	assert.Equal(t, provider.CircuitOpen, health.CircuitState("a", "test-model"))
}

// In a plan pool the sibling accounts would judge the request the same way:
// the pool stays in rotation.
func TestRequestRejection_PoolStaysInRotation(t *testing.T) {
	engine, health := newJudgingEngine(true)
	routes := poolAccounts("pool", 1, 2, 3)
	calls := &recordingCalls{}
	for i := 0; i < 3; i++ {
		result := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
			calls.note(route)
			return nil, clientRejection
		})
		require.ErrorIs(t, result.FinalError, clientRejection)
	}
	assert.Equal(t, []string{"pool#1", "pool#1", "pool#1"}, calls.called)
	for _, route := range routes {
		assert.Equal(t, provider.CircuitClosed, health.CircuitState(route.HealthKey(), route.ProviderModel))
	}
}

// An operator's quota rule on a 400 is the operator saying it is the route's
// fault; it is honoured as before.
func TestRequestRejection_QuotaRuleStillFailsOver(t *testing.T) {
	outOfCapacity := provider.ErrorFromResponse(http.StatusBadRequest,
		[]byte(`{"error":{"message":"no capacity","code":"vendor_out_of_capacity"}}`), nil)
	ch := newTwoNodeChain(t, true, func(node string) error {
		if node == "a" {
			return outOfCapacity
		}
		return nil
	})
	ch.engine.SetClassifier(quotaClassifier("code", "vendor_out_of_capacity", "account"))
	res, err := ch.run(false)
	require.NoError(t, err)
	assert.Equal(t, "b", res.Route.Provider.Name())
	assert.True(t, res.Attempts[0].Persistent)
	assert.Equal(t, provider.CircuitOpen, ch.health.CircuitState("a", "test-model"))
}

// A prompt over this model's context window is the model's limit, not the
// request's fault: the chain moves on to a node that may have a larger
// window, and nothing is recorded against the one that refused. Treating it
// like any other verdict on the request had stopped the chain at the first
// model, where a bigger fallback used to serve it.
func TestRequestVerdict_ContextLengthMovesOn(t *testing.T) {
	tooLong := provider.ErrorFromResponse(http.StatusBadRequest,
		[]byte(`{"error":{"message":"This model's maximum context length is 8192 tokens. However, your messages resulted in 9000 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`), nil)
	for _, classified := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			name := "non-stream"
			if stream {
				name = "stream"
			}
			if classified {
				name += "/with classifier"
			} else {
				name += "/without classifier"
			}
			t.Run(name, func(t *testing.T) {
				ch := newTwoNodeChain(t, classified, func(node string) error {
					if node == "a" {
						return tooLong
					}
					return nil
				})
				res, err := ch.run(stream)
				require.NoError(t, err)
				assert.Equal(t, "b", res.Route.Provider.Name(), "the node with room for the prompt serves")
				assert.Equal(t, map[string]int{"a": 1, "b": 1}, ch.calls)
				assert.Equal(t, provider.CircuitClosed, ch.health.CircuitState("a", "test-model"), "nothing is held against the model that had no room")
				require.Len(t, res.Attempts, 2)
				assert.False(t, res.Attempts[0].Persistent)
			})
		}
	}
	// Every node refusing: the last refusal is the client's, and still
	// nothing is recorded.
	ch := newTwoNodeChain(t, true, func(string) error { return tooLong })
	_, err := ch.run(false)
	require.ErrorIs(t, err, tooLong)
	assert.Equal(t, map[string]int{"a": 1, "b": 1}, ch.calls)
	assert.Equal(t, provider.CircuitClosed, ch.health.CircuitState("a", "test-model"))
	assert.Equal(t, provider.CircuitClosed, ch.health.CircuitState("b", "test-model"))
}

// A 400 or a 403 whose body is not JSON is a page from something in front of
// the API — a proxy's or a WAF's block notice — and no verdict at all: not on
// the request, which the API never saw, and not on the credential. One
// client's payload may have tripped it, so it is not allowed to open a
// circuit at once (one such page used to take the route out for half an
// hour): it only counts, like a transient failure. And the request moves on —
// the next node is not behind that proxy.
func TestRequestVerdict_AProxyPageOnlyCountsAndMovesOn(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		status := status
		t.Run(http.StatusText(status), func(t *testing.T) {
			page := provider.ErrorFromResponse(status, []byte("<html><body><h1>"+http.StatusText(status)+"</h1></body></html>"), nil)
			verdict := NewErrorClassifier(stubLoader{}, time.Hour).Classify("openai_compatible", page)
			assert.False(t, verdict.Persistent, "no one-strike circuit for a page")
			assert.False(t, verdict.RequestRejection)
			assert.True(t, verdict.ProxyPage)

			newCounting := func(threshold int) (*FallbackEngine, *provider.HealthTracker, func(error) (*FallbackResult, error)) {
				health := provider.NewHealthTrackerWithConfig(threshold, time.Minute)
				engine := NewFallbackEngine(health, router.FallbackConfig{})
				engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
				calls := map[string]int{}
				routes := []*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")}
				ask := func(aAnswers error) (*FallbackResult, error) {
					res := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
						calls[route.Provider.Name()]++
						if err := aAnswers; err != nil && route.Provider.Name() == "a" {
							return nil, err
						}
						return "ok", nil
					})
					return res, res.FinalError
				}
				return engine, health, ask
			}
			_, health, ask := newCounting(3)

			// The chain moves on at once, and nothing opens.
			res, err := ask(page)
			require.NoError(t, err)
			assert.Equal(t, "b", res.Route.Provider.Name(), "the page is passed on: the next node is not behind that proxy")
			assert.Equal(t, provider.CircuitClosed, health.CircuitState("a", "test-model"), "a page counts, and one count opens nothing")

			// An upstream that answers every request that way still drops out
			// after the usual threshold.
			_, _ = ask(page)
			assert.Equal(t, provider.CircuitClosed, health.CircuitState("a", "test-model"))
			_, _ = ask(page)
			assert.Equal(t, provider.CircuitOpen, health.CircuitState("a", "test-model"), "the third page in a row opens the circuit, as any third failure would")
			res, err = ask(page)
			require.NoError(t, err)
			assert.Equal(t, "b", res.Route.Provider.Name())
		})
	}

	// A success in between starts the count over: a client's odd request
	// among healthy traffic never adds up to an outage.
	health := provider.NewHealthTrackerWithConfig(2, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
	calls := map[string]int{}
	routes := []*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")}
	ask := func(aAnswers error) {
		engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
			calls[route.Provider.Name()]++
			if err := aAnswers; err != nil && route.Provider.Name() == "a" {
				return nil, err
			}
			return "ok", nil
		})
	}
	page := provider.ErrorFromResponse(http.StatusForbidden, []byte("Forbidden"), nil)
	ask(page)
	ask(nil)
	ask(page)
	assert.Equal(t, provider.CircuitClosed, health.CircuitState("a", "test-model"))
	assert.Equal(t, map[string]int{"a": 3, "b": 2}, calls)

	// The API's own 403, in JSON, is the credential's fault: one strike.
	dead := provider.ErrorFromResponse(http.StatusForbidden, []byte(`{"error":{"message":"Country, region, or territory not supported","type":"invalid_request_error"}}`), nil)
	verdict := NewErrorClassifier(stubLoader{}, time.Hour).Classify("openai_compatible", dead)
	assert.True(t, verdict.Persistent, "the API's own 403 is a fact about the route")
	assert.Equal(t, "account", verdict.Scope)
	assert.False(t, verdict.ProxyPage)

	// An engine without a classifier reads a page the same way.
	engine = NewFallbackEngine(provider.NewHealthTrackerWithConfig(3, time.Minute), router.FallbackConfig{})
	served := ""
	res := engine.ExecuteNonStream(context.Background(), routes, func(_ context.Context, route *router.RouteResult) (any, error) {
		if route.Provider.Name() == "a" {
			return nil, page
		}
		served = route.Provider.Name()
		return "ok", nil
	})
	require.NoError(t, res.FinalError)
	assert.Equal(t, "b", served)
}

// The classifier sees through a wrapper: /v1/messages hands the engine's
// final error on wrapped, and there a wrapped 404 used to read as no
// provider error at all.
func TestClassify_SeesAWrappedProviderError(t *testing.T) {
	c := NewErrorClassifier(stubLoader{}, time.Hour)
	missing := c.Classify("openai_compatible", fmt.Errorf("all providers failed for model m: %w", unknownModel))
	if !missing.Persistent || missing.Scope != "model" {
		t.Fatalf("a wrapped unknown model = %+v, want persistent/model", missing)
	}
	rejected := c.Classify("openai_compatible", fmt.Errorf("all providers failed for model m: %w", clientRejection))
	if !rejected.RequestRejection {
		t.Fatalf("a wrapped verdict on the request = %+v, want a request rejection", rejected)
	}
}

// Zhipu's 2013 is a plain "invalid params": the same code answers any bad
// parameter, so only the wording makes it a missing model. Judged by the
// code alone, a client's parameter error opened the model's circuit and was
// passed on to the next node.
func TestClassify_Zhipu2013ByWordingOnly(t *testing.T) {
	c := NewErrorClassifier(stubLoader{}, time.Hour)
	parameter := provider.ErrorFromResponse(http.StatusBadRequest,
		[]byte(`{"error":{"code":"2013","message":"invalid params, temperature must be between 0 and 1"}}`), nil)
	if got := c.Classify("openai_compatible", parameter); !got.RequestRejection || got.Persistent {
		t.Fatalf("a parameter error behind 2013 = %+v, want a request rejection", got)
	}
	if got := c.Classify("openai_compatible", unknownModelAs400); !got.Persistent {
		t.Fatalf("an unknown model behind 2013 = %+v, want persistent", got)
	}
}
