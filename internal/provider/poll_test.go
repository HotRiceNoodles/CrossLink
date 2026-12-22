package provider

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// P1 acceptance: PollUntil bridges sync callers to async upstreams —
// done/timeout/cancel/error semantics, backoff behavior, and the
// retryability of ErrPollTimeout.

func TestPollUntil_Done(t *testing.T) {
	t.Parallel()
	calls := 0
	err := PollUntil(context.Background(), PollConfig{
		Timeout: 5 * time.Second, Interval: 10 * time.Millisecond, MaxInterval: 50 * time.Millisecond,
	}, func(ctx context.Context) (bool, error) {
		calls++
		return calls >= 3, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 3, calls, "third poll should report done")
}

func TestPollUntil_Timeout(t *testing.T) {
	t.Parallel()
	calls := 0
	start := time.Now()
	err := PollUntil(context.Background(), PollConfig{
		Timeout: 200 * time.Millisecond, Interval: 20 * time.Millisecond, MaxInterval: 50 * time.Millisecond,
	}, func(ctx context.Context) (bool, error) {
		calls++
		return false, nil // never done
	})
	require.ErrorIs(t, err, ErrPollTimeout)
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond, "must wait the full budget")
	assert.Less(t, time.Since(start), 500*time.Millisecond, "must not run far past the budget")
	assert.Greater(t, calls, 2, "must have polled multiple times")
	assert.False(t, IsRetryableError(err) == false, "timeout must be retryable (fallback eligible)")
}

func TestPollUntil_CheckError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("auth failed")
	calls := 0
	err := PollUntil(context.Background(), PollConfig{
		Timeout: 5 * time.Second, Interval: 10 * time.Millisecond, MaxInterval: 20 * time.Millisecond,
	}, func(ctx context.Context) (bool, error) {
		calls++
		return false, sentinel
	})
	require.ErrorIs(t, err, sentinel, "check errors surface immediately")
	assert.Equal(t, 1, calls, "no retry after an error return")
}

func TestPollUntil_CtxCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	err := PollUntil(ctx, PollConfig{
		Timeout: 5 * time.Second, Interval: 10 * time.Millisecond, MaxInterval: 20 * time.Millisecond,
	}, func(ctx context.Context) (bool, error) {
		return false, nil
	})
	require.ErrorIs(t, err, context.Canceled, "caller cancellation surfaces as ctx error, not ErrPollTimeout")
}

// Backoff as documented on PollUntil: the first poll runs after Interval, each
// later one after 1.5× the previous sleep, capped at MaxInterval. The gaps are
// read off the wall clock, so the schedule is large enough for a late wake-up
// to be noise: a loaded machine wakes timers tens to hundreds of milliseconds
// late, and the 15-50ms margins this test used to allow flaked on that.
func TestPollUntil_Backoff(t *testing.T) {
	t.Parallel()
	cfg := PollConfig{Timeout: 12 * time.Second, Interval: 200 * time.Millisecond, MaxInterval: time.Second}
	nominal := []time.Duration{
		200 * time.Millisecond, 300 * time.Millisecond, 450 * time.Millisecond, 675 * time.Millisecond,
		// 1.5× past 675ms, and every sleep after it: capped.
		time.Second, time.Second, time.Second, time.Second,
	}
	var sleeps []time.Duration
	// Instrument: track the intervals between check invocations.
	last := time.Now()
	err := PollUntil(context.Background(), cfg, func(ctx context.Context) (bool, error) {
		now := time.Now()
		sleeps = append(sleeps, now.Sub(last))
		last = now
		return len(sleeps) >= len(nominal), nil
	})
	require.NoError(t, err)
	require.Len(t, sleeps, len(nominal))
	const late = 500 * time.Millisecond // how far behind a timer may fire
	for i, want := range nominal {
		assert.GreaterOrEqual(t, sleeps[i], want-5*time.Millisecond, "sleep %d fired early", i)
		assert.LessOrEqual(t, sleeps[i], want+late, "sleep %d fired late", i)
	}
}

func TestPollConfigFromExtra(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		extra string
		want  PollConfig
	}{
		{"empty → defaults", ``, PollConfig{Timeout: 120 * time.Second, Interval: 3 * time.Second, MaxInterval: 5 * time.Second}},
		{"valid values", `{"poll_timeout_seconds":300,"poll_interval_ms":2000,"poll_max_interval_ms":8000}`,
			PollConfig{Timeout: 300 * time.Second, Interval: 2 * time.Second, MaxInterval: 8 * time.Second}},
		// The admin form seeds untouched defaults as JSON STRINGS ("120" not
		// 120) — the runtime read side must honor them, not discard the whole
		// config (int-typed unmarshal fails on the first quoted value).
		{"quoted-string values (admin form wire form)", `{"poll_timeout_seconds":"300","poll_interval_ms":"2000","poll_max_interval_ms":"8000"}`,
			PollConfig{Timeout: 300 * time.Second, Interval: 2 * time.Second, MaxInterval: 8 * time.Second}},
		{"timeout too low → default", `{"poll_timeout_seconds":5}`, PollConfig{Timeout: 120 * time.Second, Interval: 3 * time.Second, MaxInterval: 5 * time.Second}},
		{"timeout too high → default", `{"poll_timeout_seconds":7200}`, PollConfig{Timeout: 120 * time.Second, Interval: 3 * time.Second, MaxInterval: 5 * time.Second}},
		{"interval too low → default", `{"poll_interval_ms":100}`, PollConfig{Timeout: 120 * time.Second, Interval: 3 * time.Second, MaxInterval: 5 * time.Second}},
		{"max < interval → degenerate", `{"poll_interval_ms":5000,"poll_max_interval_ms":1000}`,
			PollConfig{Timeout: 120 * time.Second, Interval: 5 * time.Second, MaxInterval: 5 * time.Second}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PollConfigFromExtra([]byte(tc.extra))
			assert.Equal(t, tc.want, got)
		})
	}
}
