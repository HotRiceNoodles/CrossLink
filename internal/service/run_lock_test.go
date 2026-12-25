package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	sqlite "github.com/glebarez/sqlite"
)

// The fleet-wide run lock lets one holder in; a second is refused until the
// first gives it back, or its TTL passes; and Redis gone is not a gate.
func TestRedisRunLock(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	ctx := context.Background()
	lock := RedisRunLock(rdb, "job", time.Minute)

	release, ok := lock(ctx)
	require.True(t, ok, "the first taker runs")
	_, ok = lock(ctx)
	assert.False(t, ok, "a second replica skips the cycle")
	release()
	release2, ok := lock(ctx)
	require.True(t, ok, "given back, it is taken again")

	// The holder dies mid-cycle: the TTL frees the lock, not a release.
	release2()
	stale, ok := lock(ctx)
	require.True(t, ok)
	mr.FastForward(time.Minute + time.Second)
	release4, ok := lock(ctx)
	require.True(t, ok, "after the TTL")
	// A stale release from the dead holder must not free the living one.
	stale()
	_, ok = lock(ctx)
	assert.False(t, ok, "the living holder's lock stands")
	release4()

	// A nil client, and a Redis that fails: run rather than skip.
	_, ok = RedisRunLock(nil, "job", time.Minute)(ctx)
	assert.True(t, ok)
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
	_, ok = RedisRunLock(dead, "job", time.Minute)(ctx)
	assert.True(t, ok, "Redis failed: the caller runs as a single instance does")
}

// The scheduled cycles of the DataLens aggregator go through the lock: a
// refused cycle is skipped, a granted one that succeeded keeps the lock.
func TestDataLensAggregator_ScheduledRunLock(t *testing.T) {
	t.Parallel()
	db := newAggSQLite(t)
	svc := NewDataLensAggregatorService(db, dialecttest.SQLite(), config.DataLensConfig{Agg: config.DataLensAggConfig{Interval: "20ms"}})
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
	for time.Now().Before(deadline) && asked.Load() < 6 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	assert.GreaterOrEqual(t, asked.Load(), int32(6), "the lock is asked before every scheduled cycle")
	// The last granted cycle may still be running when the loop is cancelled:
	// every cycle that finished released.
	assert.LessOrEqual(t, released.Load(), granted.Load())
	assert.GreaterOrEqual(t, granted.Load(), int32(3), "the odd cycles run")
	assert.Equal(t, (asked.Load()+1)/2, granted.Load(), "the even cycles are skipped")
}

// fleetLock stands in for RedisRunLock wired with an interval-long TTL: taken
// once, it stays taken until the TTL passes, unless a failed cycle gives it back.
type fleetLock struct {
	mu       sync.Mutex
	ttl      time.Duration
	heldTill time.Time
	grants   []time.Time // when each grant was made, under mu
	granted  atomic.Int32
	given    atomic.Int32
}

func (l *fleetLock) take(context.Context) (func(), bool) {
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
func (l *fleetLock) spanThrough(n int) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.grants) < n {
		return 0, false
	}
	return l.grants[n-1].Sub(l.grants[0]), true
}

// Two replicas tick out of phase — one added later does not share the others'
// start time — and still one cycle runs per interval across both. A lock given
// back when a cycle ends would let each of them run its own (found on a live
// two-replica instance: 30 cycles each in 65 seconds at a 20-second interval).
//
// What is checked is how long `cycles` cycles take, not how many fit into a
// fixed sleep: a busy machine only makes the cycles later, and counting them
// in a fixed time failed there about once in forty runs. While the lock holds,
// no two cycles can be closer together than its life, so `cycles` of them
// take at least that long; one each per replica would take about half. A
// deadline well above the nominal time keeps the loop from waiting for ever.
func TestDataLensAggregator_OneCyclePerIntervalAcrossReplicas(t *testing.T) {
	t.Parallel()
	const interval = 40 * time.Millisecond
	lock := &fleetLock{ttl: interval - 6*time.Millisecond}
	cfg := config.DataLensConfig{Agg: config.DataLensAggConfig{Interval: interval.String(), Lookback: "2m"}}
	run := func(replica string) context.CancelFunc {
		svc := NewDataLensAggregatorService(newAggSQLiteNamed(t, t.Name()+"-"+replica), dialecttest.SQLite(), cfg)
		svc.SetScheduledRunLock(lock.take)
		ctx, cancel := context.WithCancel(context.Background())
		go svc.Run(ctx)
		return cancel
	}
	stopA := run("a")
	time.Sleep(interval / 2)
	stopB := run("b")

	const cycles = 20
	deadline := time.Now().Add(10 * time.Second)
	for lock.granted.Load() < cycles && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Counted before the stop: a cycle in flight when the contexts are cancelled
	// fails — nothing was computed — and gives the lock back, as it should.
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

// A cycle that fails gives the lock back: nothing was computed, so a replica
// may be granted again at its next tick.
func TestDataLensAggregator_FailedCycleGivesTheLockBack(t *testing.T) {
	t.Parallel()
	// no tables: every level of the cycle fails
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() }) // as newAggSQLiteNamed: not to hand the database to the next run
	lock := &fleetLock{ttl: time.Minute}
	svc := NewDataLensAggregatorService(db, dialecttest.SQLite(), config.DataLensConfig{Agg: config.DataLensAggConfig{Interval: "20ms"}})
	svc.SetScheduledRunLock(lock.take)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && lock.granted.Load() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	time.Sleep(50 * time.Millisecond) // the cycle in flight finishes and gives the lock back
	assert.GreaterOrEqual(t, lock.granted.Load(), int32(3), "a failed cycle does not keep the lock: the same replica is granted again at its next tick")
	assert.Equal(t, lock.granted.Load(), lock.given.Load(), "every failed cycle gave the lock back")
}
