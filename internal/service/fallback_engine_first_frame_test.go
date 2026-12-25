package service

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// Connected is not served. A stream handed on at its headers was booked as its
// route's success whatever came next — an upstream that opened the stream only
// to fail the request in its first frame, one that closed it at once, one that
// went silent until the idle watchdog closed it: the client got a 200 that
// ended in stream_interrupted, and the next route was never asked.

const firstFrameModel = "test-model"

func serves(name string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 2)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "served by " + name}}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func drainStream(ch <-chan domain.SSEChunk) {
	for range ch {
	}
}

func assertServedBy(t *testing.T, res *FallbackResult, name string) {
	t.Helper()
	if res.FinalError != nil {
		t.Fatalf("the chain must be served by %q, got %v", name, res.FinalError)
	}
	if res.Route == nil || res.Route.Provider.Name() != name {
		t.Fatalf("served by %v, want %q", res.Route, name)
	}
	if res.FallbackCount != 1 {
		t.Fatalf("FallbackCount = %d, want 1 (the route that failed first)", res.FallbackCount)
	}
	if len(res.Attempts) != 2 || res.Attempts[0].Success || res.Attempts[0].ProviderName != "a" || !res.Attempts[1].Success {
		t.Fatalf("attempts = %+v", res.Attempts)
	}
}

func TestExecuteStream_AStreamThatEndsBeforeItsFirstFrameFailsTheRoute(t *testing.T) {
	t.Parallel()

	health := provider.NewHealthTrackerWithConfig(1, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	res := engine.ExecuteStream(context.Background(), makeRoutes("a", "b"), func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		if route.Provider.Name() == "a" {
			ch := make(chan domain.SSEChunk)
			close(ch) // the headers came, then the stream ended
			return ch, nil
		}
		return serves("b")
	})

	assertServedBy(t, res, "b")
	if got := res.Attempts[0].ErrorType; got != provider.ErrorServer {
		t.Fatalf("the failed attempt is typed %q, want server", got)
	}
	drainStream(res.StreamCh)
	if health.IsHealthyModel("a", firstFrameModel) {
		t.Fatal("a route whose stream never showed a frame is still healthy (threshold 1)")
	}
	if !health.IsHealthyModel("b", firstFrameModel) {
		t.Fatal("the route that served is not healthy")
	}
}

// The upstream's error frame as the first frame is that error — classified as
// if it had come under the status its type names.
func TestExecuteStream_AnErrorFrameAsTheFirstFrameIsTheUpstreamsError(t *testing.T) {
	t.Parallel()

	t.Run("the upstream's own failure fails the route and moves on", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTrackerWithConfig(1, time.Minute)
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		res := engine.ExecuteStream(context.Background(), makeRoutes("a", "b"), func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
			if route.Provider.Name() == "a" {
				ch := make(chan domain.SSEChunk, 1)
				ch <- domain.SSEChunk{Err: provider.ErrorFromResponse(http.StatusTooManyRequests,
					[]byte(`{"error":{"message":"slow down","type":"rate_limit_error"}}`), nil)}
				close(ch)
				return ch, nil
			}
			return serves("b")
		})

		assertServedBy(t, res, "b")
		if got := res.Attempts[0].ErrorType; got != provider.ErrorRateLimit {
			t.Fatalf("the failed attempt is typed %q, want rate_limit", got)
		}
		drainStream(res.StreamCh)
		if health.IsHealthyModel("a", firstFrameModel) {
			t.Fatal("a route that answered with an error frame is still healthy (threshold 1)")
		}
	})

	t.Run("a verdict on the request ends the chain and records nothing", func(t *testing.T) {
		t.Parallel()
		health := provider.NewHealthTrackerWithConfig(1, time.Minute)
		engine := NewFallbackEngine(health, router.FallbackConfig{})
		verdict := provider.ErrorFromResponse(http.StatusBadRequest,
			[]byte(`{"error":{"message":"Invalid 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`), nil)
		res := engine.ExecuteStream(context.Background(), makeRoutes("a", "b"), func(_ context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
			if route.Provider.Name() == "a" {
				ch := make(chan domain.SSEChunk, 1)
				ch <- domain.SSEChunk{Err: verdict}
				close(ch)
				return ch, nil
			}
			t.Errorf("the next route was asked after a verdict on the request")
			return serves("b")
		})

		if !errors.Is(res.FinalError, verdict) {
			t.Fatalf("FinalError = %v, want the upstream's verdict", res.FinalError)
		}
		if !health.IsHealthyModel("a", firstFrameModel) {
			t.Fatal("a rejected request was held against the route")
		}
	})
}

// With a first-frame deadline, a route that connects and stays silent is
// failed at it: the chain moves on, and the upstream read is stopped.
func TestExecuteStream_FirstFrameTimeoutMovesOn(t *testing.T) {
	SetStreamFirstFrameTimeout(40 * time.Millisecond)
	defer SetStreamFirstFrameTimeout(0)

	health := provider.NewHealthTrackerWithConfig(1, time.Minute)
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	aStopped := make(chan struct{})
	started := time.Now()
	res := engine.ExecuteStream(context.Background(), makeRoutes("a", "b"), func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		if route.Provider.Name() == "a" {
			ch := make(chan domain.SSEChunk)
			go func() {
				<-ctx.Done() // the deadline stops the upstream read
				close(ch)
				close(aStopped)
			}()
			return ch, nil
		}
		return serves("b")
	})

	assertServedBy(t, res, "b")
	if waited := time.Since(started); waited < 30*time.Millisecond {
		t.Fatalf("the chain moved on after %s, before the first-frame deadline", waited)
	}
	if got := res.Attempts[0].ErrorType; got != provider.ErrorTimeout {
		t.Fatalf("the failed attempt is typed %q, want timeout", got)
	}
	drainStream(res.StreamCh)
	select {
	case <-aStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the silent route's upstream read was not stopped")
	}
}

// While the chain waits, the waiter is told — from the context or set on the
// engine — and stops being told once the first frame is in.
func TestExecuteStream_TheWaiterIsToldWhileTheFirstFrameIsOutstanding(t *testing.T) {
	SetStreamKeepAliveInterval(5 * time.Millisecond)
	defer SetStreamKeepAliveInterval(0)

	slowFirstFrame := func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		ch := make(chan domain.SSEChunk, 1)
		go func() {
			time.Sleep(60 * time.Millisecond)
			ch <- domain.SSEChunk{Done: true}
			close(ch)
		}()
		return ch, nil
	}

	var fromEngine atomic.Int32
	engine := NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{})
	engine.SetStreamWaitingHook(func(route *router.RouteResult) {
		if route == nil || route.Provider.Name() != "a" {
			t.Errorf("told about %v, want route a", route)
		}
		fromEngine.Add(1)
	})
	drainStream(engine.ExecuteStream(context.Background(), makeRoutes("a"), slowFirstFrame).StreamCh)
	told := fromEngine.Load()
	if told < 3 {
		t.Fatalf("told %d times in 60ms at a 5ms interval", told)
	}
	time.Sleep(30 * time.Millisecond)
	if fromEngine.Load() != told {
		t.Fatalf("told again after the first frame: %d, was %d", fromEngine.Load(), told)
	}

	var fromContext atomic.Int32
	ctx := ContextWithStreamWaiting(context.Background(), func(*router.RouteResult) { fromContext.Add(1) })
	drainStream(NewFallbackEngine(provider.NewHealthTracker(), router.FallbackConfig{}).ExecuteStream(ctx, makeRoutes("a"), slowFirstFrame).StreamCh)
	if fromContext.Load() == 0 {
		t.Fatal("the hook carried by the context was never called")
	}
}
