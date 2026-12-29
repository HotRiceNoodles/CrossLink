package service

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// runLockKeyPrefix namespaces the scheduled jobs' fleet-wide locks.
const runLockKeyPrefix = "cl:run:"

// RedisRunLock is the lock a scheduled background job takes so that ONE
// cycle runs per interval across the fleet, whatever the replicas' phases
// (docs/design/stateless-scale-out.md §3.3). Replicas started at different
// times tick at different moments, so "one at a time" is not enough: a lock
// given back when a cycle ends is free again by the time the next replica
// ticks. The holder keeps it for the interval — the TTL is wired a little
// shorter than the interval, so it has expired by the holder's next tick —
// and every replica ticking inside the interval skips. For a job whose cycle
// replaces what it computes — a window deleted and re-inserted — that also
// keeps two replicas from racing.
//
// The lock is an optimization, never a gate: without Redis, or when Redis
// fails, the caller runs as a single-instance deployment does. A cycle that
// fails gives the lock back, so another replica retries at its own tick; a
// replica that dies mid-cycle holds the lock until the TTL, and no longer.
//
// IntervalRunLock is that lock for a job that ticks once per interval: the
// TTL stops just short of the interval — expired by the holder's next tick,
// free for whichever replica ticks first after that, and never so short
// that a slow cycle outlivives it. Replicas are rarely started together, so
// their ticks rarely coincide.
func IntervalRunLock(rdb *redis.Client, name string, interval time.Duration) func(context.Context) (release func(), ok bool) {
	hold := interval - 2*time.Second
	if hold < interval/2 {
		hold = interval / 2
	}
	return RedisRunLock(rdb, name, hold)
}

func RedisRunLock(rdb *redis.Client, name string, ttl time.Duration) func(context.Context) (release func(), ok bool) {
	key := runLockKeyPrefix + name
	return func(ctx context.Context) (func(), bool) {
		if rdb == nil {
			return func() {}, true
		}
		token := uuid.NewString()
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		set, err := rdb.SetArgs(ctx, key, token, redis.SetArgs{Mode: "NX", TTL: ttl}).Result()
		switch {
		case errors.Is(err, redis.Nil):
			return nil, false // held by another replica
		case err != nil:
			return func() {}, true // Redis failed: run rather than skip
		}
		if set != "OK" {
			return nil, false
		}
		return func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			// Given back only by its holder: a cycle that outlived its TTL
			// must not release the next holder's lock.
			const give = `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) end`
			_ = rdb.Eval(ctx, give, []string{key}, token).Err()
		}, true
	}
}
