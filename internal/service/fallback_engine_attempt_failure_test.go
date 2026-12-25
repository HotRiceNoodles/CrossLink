package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// The most common upstream failure is a route that accepts the connection and
// never answers. Its per-attempt deadline cancels with the very error a client
// disconnect does, and the engine read both as "the client went away": it
// stopped the chain, recorded nothing and answered 502 while the next node
// was healthy. While the request itself is live the attempt failed on the
// gateway's side of the wire.

// transportTimeout is the stream transport's header timeout as net/http hands
// it back (a net.Error that says Timeout, no context error underneath).
type transportTimeout struct{}

func (transportTimeout) Error() string   { return "net/http: timeout awaiting response headers" }
func (transportTimeout) Timeout() bool   { return true }
func (transportTimeout) Temporary() bool { return true }

var unanswerable = []struct {
	name string
	err  error
	want provider.ErrorType
}{
	{"the attempt's own deadline", fmt.Errorf("send request: %w", context.DeadlineExceeded), provider.ErrorTimeout},
	{"the transport's header timeout", fmt.Errorf("send request: %w", transportTimeout{}), provider.ErrorTimeout},
	{"a 200 whose body cannot be read", errors.New("decode response: invalid character 'h' looking for beginning of value"), provider.ErrorServer},
}

func TestExecuteNonStream_RouteThatDidNotAnswerIsCountedAndMovedPast(t *testing.T) {
	t.Parallel()
	for _, tc := range unanswerable {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			health := provider.NewHealthTrackerWithConfig(2, time.Minute)
			engine := NewFallbackEngine(health, router.FallbackConfig{})
			engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
			calls := map[string]int{}
			ask := func() *FallbackResult {
				return engine.ExecuteNonStream(context.Background(),
					[]*router.RouteResult{makeRouteTyped("a", "openai_compatible"), makeRouteTyped("b", "openai_compatible")},
					func(_ context.Context, route *router.RouteResult) (any, error) {
						calls[route.Provider.Name()]++
						if route.Provider.Name() == "a" {
							return nil, tc.err
						}
						return "ok", nil
					})
			}

			result := ask()
			if result.Response != "ok" || result.Route.Provider.Name() != "b" {
				t.Fatalf("the healthy next node must serve the request; got response=%v route=%v err=%v", result.Response, result.Route, result.FinalError)
			}
			if len(result.Attempts) != 2 || result.Attempts[0].ErrorType != tc.want || result.Attempts[0].Error == nil {
				t.Fatalf("the failed attempt must carry its type %q on the timeline; got %+v", tc.want, result.Attempts)
			}
			if calls["a"] != 1 || calls["b"] != 1 {
				t.Fatalf("one attempt per node expected, got %v", calls)
			}
			if !health.IsHealthyModel("a", "test-model") {
				t.Fatal("one failure is below the threshold of two")
			}

			ask()
			if health.IsHealthyModel("a", "test-model") {
				t.Fatal("the second failure must open the circuit of the route that does not answer")
			}
			ask()
			if calls["a"] != 2 {
				t.Fatalf("an open circuit must keep requests off the route; it was called %d times", calls["a"])
			}
		})
	}
}

// A client that went away is still nobody's failure: the chain stops and
// nothing is recorded.
func TestExecuteNonStream_ClientCancelStopsTheChainAndRecordsNothing(t *testing.T) {
	t.Parallel()
	health := provider.NewHealthTrackerWithConfig(1, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	engine.SetClassifier(NewErrorClassifier(stubLoader{}, time.Hour))
	calls := map[string]int{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := engine.ExecuteNonStream(ctx, makeRoutes("a", "b"), func(_ context.Context, route *router.RouteResult) (any, error) {
		calls[route.Provider.Name()]++
		return nil, fmt.Errorf("send request: %w", context.Canceled)
	})
	if result.Response != nil || result.FinalError == nil || len(result.Attempts) != 1 || result.Attempts[0].ErrorType != "" {
		t.Fatalf("a cancelled request must stop at the first node, untyped: %+v", result)
	}
	if calls["a"] != 1 || calls["b"] != 0 {
		t.Fatalf("the chain must stop; calls=%v", calls)
	}
	if !health.IsHealthyModel("a", "test-model") {
		t.Fatal("the client's cancellation was counted against the route")
	}
}

// The same for a stream's connection phase.
func TestExecuteStream_RouteThatDidNotAnswerIsCountedAndMovedPast(t *testing.T) {
	t.Parallel()
	for _, tc := range unanswerable {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			health := provider.NewHealthTrackerWithConfig(1, time.Minute)
			engine := NewFallbackEngine(health, router.FallbackConfig{})
			calls := map[string]int{}
			result := engine.ExecuteStream(context.Background(), makeRoutes("a", "b"), func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
				calls[route.Provider.Name()]++
				if route.Provider.Name() == "a" {
					return nil, tc.err
				}
				ch := make(chan domain.SSEChunk, 1)
				ch <- domain.SSEChunk{Done: true}
				close(ch)
				return ch, nil
			})
			if result.FinalError != nil || result.Route == nil || result.Route.Provider.Name() != "b" || result.StreamCh == nil {
				t.Fatalf("the healthy next node must serve the stream; got route=%v err=%v", result.Route, result.FinalError)
			}
			for range result.StreamCh {
			}
			if calls["a"] != 1 || calls["b"] != 1 {
				t.Fatalf("one attempt per node expected, got %v", calls)
			}
			if health.IsHealthyModel("a", "test-model") {
				t.Fatal("the route that did not answer must be counted against (threshold 1)")
			}
		})
	}
}

// streamsFrom is a connectFn whose route "a" streams what cut says and whose
// route "b" streams a whole answer.
type streamShape struct {
	cut       bool // end without the terminal marker
	neverSend bool // connect, then stay silent until the caller goes away
	firstOnly bool // one frame, then silence until the caller goes away
}

func connectAs(shapes map[string]streamShape) func(context.Context, *router.RouteResult) (<-chan domain.SSEChunk, error) {
	return func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		shape := shapes[route.Provider.Name()]
		ch := make(chan domain.SSEChunk, 2)
		if shape.neverSend || shape.firstOnly {
			go func() {
				if shape.firstOnly {
					ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Content: "half a sen"}}}}}
				}
				<-ctx.Done()
				close(ch)
			}()
			return ch, nil
		}
		go func() {
			defer close(ch)
			ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Content: "half a sen"}}}}}
			if shape.cut {
				return
			}
			stop := "stop"
			ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, FinishReason: &stop}}}}
			ch <- domain.SSEChunk{Done: true}
		}()
		return ch, nil
	}
}

// A stream used to count as a success the moment it connected, so an upstream
// that accepts the request and then dies — a cut body, silence until the idle
// watchdog — never opened a circuit and closed every half-open one at that.
func TestExecuteStream_VerdictWaitsForTheTerminalMarker(t *testing.T) {
	t.Parallel()
	const name, model = "a", "test-model"
	drain := func(ch <-chan domain.SSEChunk) {
		for range ch {
		}
	}

	t.Run("streams that end without the marker open the circuit", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTrackerWithConfig(2, time.Minute)
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		for i := 0; i < 2; i++ {
			res := engine.ExecuteStream(context.Background(), makeRoutes(name), connectAs(map[string]streamShape{name: {cut: true}}))
			if res.FinalError != nil {
				t.Fatalf("the stream connects; err=%v", res.FinalError)
			}
			drain(res.StreamCh)
			// The verdict is in by the time the client's channel closes.
			if opened := i == 1; health.IsHealthyModel(name, model) == opened {
				t.Fatalf("attempt %d: circuit open = %v", i+1, opened)
			}
		}
	})

	t.Run("a whole stream starts the count over", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTrackerWithConfig(2, time.Minute)
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		health.RecordTransientFailure(name, model, 0) // one strike already
		drain(engine.ExecuteStream(context.Background(), makeRoutes(name), connectAs(map[string]streamShape{name: {}})).StreamCh)
		drain(engine.ExecuteStream(context.Background(), makeRoutes(name), connectAs(map[string]streamShape{name: {cut: true}})).StreamCh)
		if !health.IsHealthyModel(name, model) {
			t.Fatal("one cut stream after a whole one is one strike, not two")
		}
	})

	// Connected is not served: the chain waits for the stream's first frame
	// (see awaitFirstFrame), and a client that leaves during that wait is as
	// little the route's doing as one that leaves after it.
	t.Run("a client that walks out while the stream is still waiting for its first frame is nobody's failure", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTrackerWithConfig(1, time.Minute)
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan *FallbackResult, 1)
		go func() {
			done <- engine.ExecuteStream(ctx, makeRoutes(name), connectAs(map[string]streamShape{name: {neverSend: true}}))
		}()
		cancel() // the client closes the connection
		res := <-done
		if res.FinalError != nil {
			t.Fatalf("a client that leaves is nobody's failure and ends no chain; got %v", res.FinalError)
		}
		// Handed on already over: the caller books it as the stream the client
		// walked out of, with nothing in it.
		if item, ok := <-res.StreamCh; ok {
			t.Fatalf("the stream never started, yet a frame came out of it: %+v", item)
		}
		if res.Route == nil || res.Route.Provider.Name() != name {
			t.Fatalf("the route that was being waited on is named for the booking: %+v", res.Route)
		}
		if !health.IsHealthyModel(name, model) {
			t.Fatal("the client's disconnect was counted against the route (threshold 1)")
		}
	})

	t.Run("a client that walks out mid-stream is nobody's failure", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTrackerWithConfig(1, time.Minute)
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		ctx, cancel := context.WithCancel(context.Background())
		// The first frame is in: the stream was handed on, and then went silent.
		res := engine.ExecuteStream(ctx, makeRoutes(name), connectAs(map[string]streamShape{name: {firstOnly: true}}))
		if res.FinalError != nil {
			t.Fatalf("the stream's first frame arrived; err=%v", res.FinalError)
		}
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			drain(res.StreamCh)
		}()
		cancel() // the client closes the connection mid-stream
		<-drained
		if !health.IsHealthyModel(name, model) {
			t.Fatal("the client's disconnect was counted against the route (threshold 1)")
		}
	})

	t.Run("the chunks reach the consumer unchanged", func(t *testing.T) {
		t.Parallel()
		engine := NewFallbackEngine(provider.NewHealthTrackerWithConfig(2, time.Minute), router.FallbackConfig{})
		res := engine.ExecuteStream(context.Background(), makeRoutes(name), connectAs(map[string]streamShape{name: {}}))
		var got []domain.SSEChunk
		for item := range res.StreamCh {
			got = append(got, item)
		}
		if len(got) != 3 || got[0].Chunk == nil || got[1].Chunk == nil || !got[2].Done {
			t.Fatalf("the stream's three chunks must come through as they were; got %+v", got)
		}
	})
}

func TestAttemptFailureType(t *testing.T) {
	t.Parallel()
	for _, tc := range unanswerable {
		if got := provider.AttemptFailureType(tc.err); got != tc.want {
			t.Errorf("%s: want %q, got %q", tc.name, tc.want, got)
		}
	}
	if got := provider.AttemptFailureType(fmt.Errorf("send request: %w", context.Canceled)); got != provider.ErrorNetwork {
		t.Errorf("a connection the gateway itself lost is a network failure, got %q", got)
	}
	if provider.AttemptFailureType(nil) != provider.ErrorServer || !provider.AttemptTimeout(fmt.Errorf("x: %w", context.DeadlineExceeded)) {
		t.Error("nil is nobody's failure; a deadline is a timeout")
	}
}
