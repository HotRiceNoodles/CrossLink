package service

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// A job that ticks once per interval holds the lock for just under that
// interval: long enough that no other replica runs in it, free again by the
// holder's next tick. A short interval keeps at least half of it.
func TestIntervalRunLock(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	ctx := context.Background()

	const interval = time.Hour
	lock := IntervalRunLock(rdb, "job", interval)
	_, ok := lock(ctx)
	require.True(t, ok, "the first taker runs")
	mr.FastForward(interval/2 + time.Second)
	_, ok = lock(ctx)
	assert.False(t, ok, "still held well past half of the interval")
	mr.FastForward(interval/2 - 4*time.Second)
	_, ok = lock(ctx)
	assert.False(t, ok, "held until just before the interval is over")
	mr.FastForward(2 * time.Second)
	_, ok = lock(ctx)
	assert.True(t, ok, "expired by the holder's next tick")

	short := IntervalRunLock(rdb, "short", 2*time.Second)
	_, ok = short(ctx)
	require.True(t, ok)
	mr.FastForward(time.Second - 100*time.Millisecond)
	_, ok = short(ctx)
	assert.False(t, ok, "a short interval keeps the lock for half of it")
	mr.FastForward(time.Second)
	_, ok = short(ctx)
	assert.True(t, ok)
}
