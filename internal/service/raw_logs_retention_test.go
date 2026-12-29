package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/usagepart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// retentionSettings is a runtime settings source with only the raw-log
// retention in it.
type retentionSettings struct {
	days      int
	exportDir string
}

func (s retentionSettings) DataLens() config.DataLensConfig {
	return config.DataLensConfig{Retention: config.DataLensRetention{RawLogsDays: s.days, ExportDir: s.exportDir}}
}

// settledRetention is the retention of a process that has been up for longer
// than the warmup, on a connection whose usage_logs is partitioned by month.
// enforce stands in for dropping the months.
func settledRetention(cfg config.DataLensRetention, enforce func(context.Context, int, string) error) *RawLogsRetentionService {
	svc := NewRawLogsRetentionService(nil, true, 0, cfg)
	svc.enforce = enforce
	svc.startedAt = time.Now().Add(-2 * svc.retentionWarmup)
	return svc
}

// retentionLock stands in for IntervalRunLock: taken once, it stays taken
// until the TTL passes, unless a failed cycle gives it back.
type retentionLock struct {
	mu       sync.Mutex
	ttl      time.Duration
	heldTill time.Time
	grants   []time.Time // when each grant was made, under mu
	granted  atomic.Int32
	given    atomic.Int32
}

func (l *retentionLock) take(context.Context) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Before(l.heldTill) {
		return nil, false
	}
	l.heldTill = now.Add(l.ttl)
	l.grants = append(l.grants, now)
	l.granted.Add(1)
	return func() {
		l.mu.Lock()
		l.heldTill = time.Time{}
		l.mu.Unlock()
		l.given.Add(1)
	}, true
}

// spanThrough is the time from the first grant to grant number n; ok is false
// until there are that many.
func (l *retentionLock) spanThrough(n int) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.grants) < n {
		return 0, false
	}
	return l.grants[n-1].Sub(l.grants[0]), true
}

// The retention is read on every cycle: 0 keeps the rows for good whatever
// the boot value said, and a change takes effect at the next cycle.
func TestRawLogsRetention_FollowsTheSettingOnEveryCycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	calls := 0
	var gotDays int
	var gotDir string
	enforce := func(_ context.Context, days int, exportDir string) error {
		calls++
		gotDays, gotDir = days, exportDir
		return nil
	}
	boot := config.DataLensRetention{RawLogsDays: 120, ExportDir: "/boot"}

	// Without a settings source the boot values apply.
	require.NoError(t, settledRetention(boot, enforce).runRetentionCycle(ctx))
	require.Equal(t, 1, calls)
	assert.Equal(t, 120, gotDays)
	assert.Equal(t, "/boot", gotDir)

	// With one, it is read every time.
	live := retentionSettings{days: 0}
	svc := settledRetention(boot, enforce)
	svc.SetSettingsProvider(live)
	require.NoError(t, svc.runRetentionCycle(ctx))
	assert.Equal(t, 1, calls, "0 keeps the rows for good, whatever the boot value said")

	svc.settings = retentionSettings{days: 150, exportDir: "/live"}
	require.NoError(t, svc.runRetentionCycle(ctx))
	assert.Equal(t, 2, calls)
	assert.Equal(t, 150, gotDays)
	assert.Equal(t, "/live", gotDir)
}

// Nothing is dropped right after a start — an upgrade compares usage_logs'
// row count with one taken just before — and never in the first quarter of
// an hour.
func TestRawLogsRetention_NothingInTheWarmupAfterAStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	calls := 0
	enforce := func(context.Context, int, string) error {
		calls++
		return nil
	}
	set := config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"}

	svc := NewRawLogsRetentionService(nil, true, 0, set)
	svc.enforce = enforce
	assert.GreaterOrEqual(t, svc.retentionWarmup, time.Hour, "a whole default interval")
	require.NoError(t, svc.runRetentionCycle(ctx))

	short := NewRawLogsRetentionService(nil, true, 20*time.Millisecond, set)
	short.enforce = enforce
	assert.GreaterOrEqual(t, short.retentionWarmup, 15*time.Minute, "a short interval does not shorten the warmup")
	require.NoError(t, short.runRetentionCycle(ctx))

	assert.Zero(t, calls, "not one pass in the warmup")
}

// A retention that cannot act is said once and is not an error: nothing was
// lost, and the next cycle could not do better.
func TestRawLogsRetention_WhatCannotActIsNotAnError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	calls := 0
	enforce := func(context.Context, int, string) error {
		calls++
		return nil
	}

	// Below the minimum, as a config file may have it: the months are not
	// even asked for.
	svc := settledRetention(config.DataLensRetention{RawLogsDays: config.RawLogsMinRetentionDays - 1, ExportDir: "/e"}, enforce)
	for i := 0; i < 2; i++ {
		require.NoError(t, svc.runRetentionCycle(ctx))
	}
	assert.Zero(t, calls)
	assert.True(t, svc.retentionWarned.Load(), "said once")

	// A usage_logs that is still a plain table, and no directory to export
	// the months to: each keeps its month without failing the cycle.
	for _, err := range []error{usagepart.ErrNotPartitioned, usagepart.ErrExportDir} {
		svc := settledRetention(config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"}, func(context.Context, int, string) error { return err })
		for i := 0; i < 2; i++ {
			require.NoError(t, svc.runRetentionCycle(ctx))
		}
		assert.True(t, svc.retentionWarned.Load(), "said once: %v", err)
	}

	// A connection whose dialect does not partition usage_logs by month.
	plain := NewRawLogsRetentionService(nil, false, 0, config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"})
	plain.enforce = enforce
	plain.startedAt = time.Now().Add(-2 * plain.retentionWarmup)
	require.NoError(t, plain.runRetentionCycle(ctx))
	assert.Zero(t, calls, "nothing to drop whole there")
}

// Anything else that goes wrong while dropping the months is the cycle's
// error: it is said every time, so that it is not mistaken for a retention
// that is doing its work.
func TestRawLogsRetention_AFailingPassIsTheCyclesError(t *testing.T) {
	t.Parallel()
	boom := errors.New("export: disk full")
	svc := settledRetention(config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"}, func(context.Context, int, string) error { return boom })
	for i := 0; i < 2; i++ {
		require.ErrorIs(t, svc.runRetentionCycle(context.Background()), boom)
	}
	assert.False(t, svc.retentionWarned.Load(), "not one of the retentions that cannot act")
}

// The scheduled cycles go through the lock: it is asked before every cycle, a
// refused one is skipped, and a granted one that succeeded keeps the lock.
func TestRawLogsRetention_ScheduledRunLock(t *testing.T) {
	t.Parallel()
	svc := NewRawLogsRetentionService(nil, true, 5*time.Millisecond, config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"})
	svc.enforce = func(context.Context, int, string) error { return nil }
	svc.startedAt = time.Now().Add(-time.Hour) // past the warmup
	var asked, granted, released atomic.Int32
	svc.SetScheduledRunLock(func(context.Context) (func(), bool) {
		if asked.Add(1)%2 == 0 {
			return nil, false // every second cycle belongs to another replica
		}
		granted.Add(1)
		return func() { released.Add(1) }, true
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && asked.Load() < 8 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	assert.GreaterOrEqual(t, asked.Load(), int32(8), "the lock is asked before every scheduled cycle")
	assert.Equal(t, (asked.Load()+1)/2, granted.Load(), "the even cycles are skipped")
	assert.Zero(t, released.Load(), "a cycle that succeeded keeps the lock")
}

// A cycle that fails gives the lock back: nothing was dropped, so a replica
// may be granted again at its next tick.
func TestRawLogsRetention_FailedCycleGivesTheLockBack(t *testing.T) {
	t.Parallel()
	lock := &retentionLock{ttl: time.Minute}
	svc := NewRawLogsRetentionService(nil, true, 5*time.Millisecond, config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"})
	svc.enforce = func(context.Context, int, string) error { return errors.New("kept: export failed") }
	svc.startedAt = time.Now().Add(-time.Hour)
	svc.SetScheduledRunLock(lock.take)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && lock.granted.Load() < 4 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	time.Sleep(20 * time.Millisecond) // the cycle in flight finishes and gives the lock back
	assert.GreaterOrEqual(t, lock.granted.Load(), int32(4), "a failed cycle does not keep the lock: the same replica is granted again at its next tick")
	assert.Equal(t, lock.granted.Load(), lock.given.Load(), "every failed cycle gave the lock back")
}

// Two replicas tick out of phase and still drop months in one cycle per
// interval across both. What is checked is how long `cycles` cycles take,
// not how many fit into a fixed sleep: while the lock holds, no two cycles
// can be closer together than its life (a busy machine only makes them
// later).
func TestRawLogsRetention_OneCyclePerIntervalAcrossReplicas(t *testing.T) {
	t.Parallel()
	const interval = 40 * time.Millisecond
	lock := &retentionLock{ttl: interval - 6*time.Millisecond}
	set := config.DataLensRetention{RawLogsDays: 120, ExportDir: "/e"}
	run := func() context.CancelFunc {
		svc := NewRawLogsRetentionService(nil, true, interval, set)
		svc.enforce = func(context.Context, int, string) error { return nil }
		svc.startedAt = time.Now().Add(-time.Hour)
		svc.SetScheduledRunLock(lock.take)
		ctx, cancel := context.WithCancel(context.Background())
		go svc.Run(ctx)
		return cancel
	}
	stopA := run()
	time.Sleep(interval / 2)
	stopB := run()

	const cycles = 20
	deadline := time.Now().Add(10 * time.Second)
	for lock.granted.Load() < cycles && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Counted before the stop: a cycle in flight when the contexts are
	// cancelled succeeds all the same, and keeps the lock.
	kept := lock.given.Load()
	stopB()
	stopA()

	require.GreaterOrEqual(t, int(lock.granted.Load()), cycles, "a cycle runs every interval")
	span, ok := lock.spanThrough(cycles)
	require.True(t, ok)
	onePerReplica := time.Duration(cycles-1) * interval / 2
	assert.GreaterOrEqual(t, span, time.Duration(cycles-1)*lock.ttl,
		"one cycle per interval across the fleet, not one per replica (that would take about %s)", onePerReplica)
	assert.Equal(t, int32(0), kept, "a cycle that succeeded keeps the lock for the interval")
}
