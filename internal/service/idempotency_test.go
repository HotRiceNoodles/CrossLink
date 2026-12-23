package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newIdemTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	_, rdb := newIdemStore(t)
	return rdb
}

func newIdemStore(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb
}

// How a test wants a cache's markers renewed: every few milliseconds, so that
// minutes can pass in the store while the renewal keeps up; or never, as when
// the holder is gone.
const (
	renewAtOnce = 5 * time.Millisecond
	renewNever  = time.Hour
)

// waitRenewed waits for a claim's renewal to set its marker's life again. A
// fixed sleep is not enough on a loaded machine: the renewal goroutine needs
// its turn and a store round trip, and under a full suite that took longer
// than the test's tens of milliseconds (seen once, with two binaries being
// built alongside).
func waitRenewed(t *testing.T, mr *miniredis.Miniredis, key string) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		renewed := mr.TTL(key) >= 100*time.Second
		if renewed || time.Now().After(deadline) {
			return renewed
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestIdempotency_TryAcquireExclusive verifies the processing marker admits
// exactly one concurrent execution per (apiKeyID, key).
func TestIdempotency_TryAcquireExclusive(t *testing.T) {
	c := NewIdempotencyCache(newIdemTestRedis(t))
	ctx := context.Background()

	releaseA, ok := c.TryAcquire(ctx, 1, "key-a")
	if !ok {
		t.Fatal("first acquire must succeed")
	}
	if _, ok := c.TryAcquire(ctx, 1, "key-a"); ok {
		t.Fatal("second concurrent acquire must fail")
	}
	// Different key / different api key are independent.
	releaseB, ok := c.TryAcquire(ctx, 1, "key-b")
	if !ok {
		t.Fatal("different key must acquire")
	}
	releaseB()
	releaseOther, ok := c.TryAcquire(ctx, 2, "key-a")
	if !ok {
		t.Fatal("different api key must acquire")
	}
	releaseOther()

	// Release makes the key immediately reusable.
	releaseA()
	releaseAgain, ok := c.TryAcquire(ctx, 1, "key-a")
	if !ok {
		t.Fatal("acquire after release must succeed")
	}
	releaseAgain()
}

// TestIdempotency_ConcurrentAcquireSingleWinner verifies the SETNX holds under
// concurrency: of N racing acquires, exactly one wins.
func TestIdempotency_ConcurrentAcquireSingleWinner(t *testing.T) {
	c := NewIdempotencyCache(newIdemTestRedis(t))
	ctx := context.Background()

	const n = 20
	var mu sync.Mutex
	winners := 0
	var releases []func()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if release, ok := c.TryAcquire(ctx, 7, "race"); ok {
				mu.Lock()
				defer mu.Unlock()
				winners++
				releases = append(releases, release)
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected exactly 1 winner among %d racers, got %d", n, winners)
	}
	releases[0]()
}

// TestIdempotency_GetMissDuringProcessing verifies a processing marker does
// not leak into the replay cache: Get still reports a miss while in flight.
func TestIdempotency_GetMissDuringProcessing(t *testing.T) {
	c := NewIdempotencyCache(newIdemTestRedis(t))
	ctx := context.Background()

	release, ok := c.TryAcquire(ctx, 1, "key-x")
	if !ok {
		t.Fatal("acquire failed")
	}
	if _, ok := c.Get(ctx, 1, "key-x"); ok {
		t.Fatal("Get must miss while the processing marker is held")
	}

	// Completing the flow: store the result, release the marker.
	if err := c.Set(ctx, 1, "key-x", &CachedResponse{StatusCode: 200, Body: []byte(`{}`)}); err != nil {
		t.Fatalf("set: %v", err)
	}
	release()
	cached, ok := c.Get(ctx, 1, "key-x")
	if !ok || cached.StatusCode != 200 {
		t.Fatalf("expected cached replay after Set, got ok=%v resp=%+v", ok, cached)
	}
}

// A request that runs longer than the marker's own life keeps its claim: the
// marker is renewed while the request is in flight. It used to expire after
// two minutes whatever the request was doing — a slow stream, a reasoning
// model — and a duplicate sent after that ran a second time.
func TestIdempotency_MarkerOutlivesALongRequest(t *testing.T) {
	mr, rdb := newIdemStore(t)
	c := newIdempotencyCache(rdb, renewAtOnce)
	ctx := context.Background()

	release, ok := c.TryAcquire(ctx, 1, "slow")
	require.True(t, ok)
	for round := 0; round < 4; round++ {
		mr.FastForward(110 * time.Second) // nearly the marker's whole life...
		require.True(t, mr.Exists("idem:proc:1:slow"), "round %d: the marker is gone before its life is up", round)
		require.True(t, waitRenewed(t, mr, "idem:proc:1:slow"), "round %d: the marker was not renewed", round) // ...and the renewal sets it again
	}
	// More than seven minutes in: still held.
	if _, ok := c.TryAcquire(ctx, 1, "slow"); ok {
		t.Fatal("the claim was lost while the request was still running")
	}

	release()
	require.False(t, mr.Exists("idem:proc:1:slow"), "the marker goes with the release")
	again, ok := c.TryAcquire(ctx, 1, "slow")
	require.True(t, ok, "the key is reusable at once")
	again()
}

// A request that never releases — its process crashed — leaves the marker to
// expire on its own, and the key is reusable after that.
func TestIdempotency_MarkerExpiresWithoutAHolder(t *testing.T) {
	mr, rdb := newIdemStore(t)
	c := newIdempotencyCache(rdb, renewNever)
	ctx := context.Background()

	abandoned, ok := c.TryAcquire(ctx, 1, "crashed")
	require.True(t, ok)
	mr.FastForward(idempotencyProcessingTTL + time.Second)
	require.False(t, mr.Exists("idem:proc:1:crashed"))

	release, ok := c.TryAcquire(ctx, 1, "crashed")
	require.True(t, ok, "the key is reusable once the marker has expired on its own")
	release()
	abandoned()
}

// A claim whose release never comes — a path that forgot to call it — is not
// renewed for the life of the process. It used to be: the marker was kept
// alive forever, and every later request with the same key was answered 409
// until restart.
func TestIdempotency_ALeakedClaimStopsBeingRenewed(t *testing.T) {
	mr, rdb := newIdemStore(t)
	c := newIdempotencyCache(rdb, renewAtOnce)
	c.holdMax = 60 * time.Millisecond
	ctx := context.Background()

	leaked, ok := c.TryAcquire(ctx, 1, "leaked")
	require.True(t, ok)
	_ = leaked                         // never called: the leak
	time.Sleep(200 * time.Millisecond) // past the bound, with renewals still ticking

	mr.FastForward(30 * time.Second)
	time.Sleep(40 * time.Millisecond) // time enough for a renewal, were there any
	require.True(t, mr.Exists("idem:proc:1:leaked"), "inside its own life the marker stays")
	require.LessOrEqual(t, mr.TTL("idem:proc:1:leaked"), 95*time.Second, "the marker was renewed past the bound: the claim is held for good")

	// Its own life over, the marker goes and the key is free again.
	mr.FastForward(idempotencyProcessingTTL + time.Second)
	require.False(t, mr.Exists("idem:proc:1:leaked"))
	again, ok := c.TryAcquire(ctx, 1, "leaked")
	require.True(t, ok, "the key is reusable after a leaked claim")
	defer again()
	leaked() // the release that came far too late
	if _, ok := c.TryAcquire(ctx, 1, "leaked"); ok {
		t.Fatal("the stale release dropped the later claim's marker")
	}
}

// A claim that is released in time is renewed for as long as it is held: the
// bound is a backstop for leaks, not a limit on how long a request may take.
func TestIdempotency_HeldClaimRenewsUntilReleased(t *testing.T) {
	mr, rdb := newIdemStore(t)
	c := newIdempotencyCache(rdb, renewAtOnce)
	c.holdMax = 400 * time.Millisecond
	ctx := context.Background()

	release, ok := c.TryAcquire(ctx, 1, "slow")
	require.True(t, ok)
	for round := 0; round < 3; round++ {
		mr.FastForward(110 * time.Second)
		require.True(t, waitRenewed(t, mr, "idem:proc:1:slow"), "round %d: the marker was not renewed", round)
	}
	release()
	require.False(t, mr.Exists("idem:proc:1:slow"))
}

// A stream cap configured longer than the bound is honoured: a stream that
// may legitimately run for that long keeps its claim all the way.
func TestIdempotency_LongerStreamCapRaisesTheBound(t *testing.T) {
	mr, rdb := newIdemStore(t)
	c := newIdempotencyCache(rdb, renewAtOnce)
	c.holdMax = 60 * time.Millisecond
	SetStreamMaxDuration(2 * time.Hour)
	t.Cleanup(func() { SetStreamMaxDuration(0) })
	ctx := context.Background()

	release, ok := c.TryAcquire(ctx, 1, "long-stream")
	require.True(t, ok)
	defer release()
	time.Sleep(200 * time.Millisecond) // past the plain bound

	mr.FastForward(30 * time.Second)
	time.Sleep(40 * time.Millisecond)
	require.GreaterOrEqual(t, mr.TTL("idem:proc:1:long-stream"), 100*time.Second, "the marker stopped being renewed although the stream cap allows the request to run on")
}

// A holder that was left without its marker — the store was unreachable, the
// process stalled — and that finishes after a later request claimed the same
// key does not touch that later request's marker.
func TestIdempotency_StaleReleaseLeavesTheLaterHolderAlone(t *testing.T) {
	mr, rdb := newIdemStore(t)
	c := newIdempotencyCache(rdb, renewNever)
	ctx := context.Background()

	staleRelease, ok := c.TryAcquire(ctx, 1, "shared")
	require.True(t, ok)
	mr.FastForward(idempotencyProcessingTTL + time.Second)

	lateRelease, ok := c.TryAcquire(ctx, 1, "shared")
	require.True(t, ok, "a later request claims the key once the stale marker has expired")

	staleRelease() // the first request finishes late
	if _, ok := c.TryAcquire(ctx, 1, "shared"); ok {
		t.Fatal("the stale holder's release dropped the later request's marker")
	}
	lateRelease()
	release, ok := c.TryAcquire(ctx, 1, "shared")
	require.True(t, ok)
	release()
}

// Releasing more than once is harmless, a claim that failed open releases as
// a no-op, and so does one for a key that was never protected.
func TestIdempotency_ReleaseIsHarmless(t *testing.T) {
	c := NewIdempotencyCache(newIdemTestRedis(t))
	ctx := context.Background()

	release, ok := c.TryAcquire(ctx, 1, "twice")
	require.True(t, ok)
	release()
	release()
	after, ok := c.TryAcquire(ctx, 1, "twice")
	require.True(t, ok)
	after()

	unprotected, ok := c.TryAcquire(ctx, 1, "")
	require.True(t, ok, "an invalid key is never protected")
	require.NotNil(t, unprotected)
	unprotected()

	down := NewIdempotencyCache(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond}))
	t.Cleanup(func() { _ = down.rdb.Close() })
	failOpen, ok := down.TryAcquire(ctx, 1, "k")
	require.True(t, ok, "a store that cannot be reached does not block the request")
	require.NotNil(t, failOpen)
	failOpen()
}
