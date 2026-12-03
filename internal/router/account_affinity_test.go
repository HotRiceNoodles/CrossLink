package router

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAffinityRedis(t *testing.T) (*miniredis.Miniredis, *AccountAffinity) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, NewAccountAffinity(rdb)
}

func TestAffinityKey(t *testing.T) {
	assert.Equal(t, "", AffinityKey("pck", ""))
	k := AffinityKey("pck", "session-abc")
	assert.Regexp(t, `^pck:[0-9a-f]{22}$`, k)
	assert.NotContains(t, k, "session-abc", "the raw session value never reaches the key")
	assert.Equal(t, k, AffinityKey("pck", "session-abc"), "stable across requests and replicas")
	assert.NotEqual(t, k, AffinityKey("sid", "session-abc"), "signals stay in separate namespaces")
}

func TestAccountAffinity_BindLookupRenewExpire(t *testing.T) {
	mr, a := newAffinityRedis(t)
	ctx := context.Background()
	key := AffinityKey("pck", "sess-1")
	store := affinityRedisKey(1, key)

	assert.Equal(t, int64(0), a.Lookup(ctx, 1, key, time.Minute), "no binding yet")
	assert.False(t, a.useMemory(), "an unbound session is the ordinary first request of every session, not a Redis fault")
	require.NoError(t, a.Bind(ctx, 1, key, 42, time.Minute))
	assert.Equal(t, int64(42), a.Lookup(ctx, 1, key, time.Minute))
	assert.Equal(t, int64(0), a.Lookup(ctx, 2, key, time.Minute), "bindings are per provider")
	assert.Equal(t, int64(0), a.Lookup(ctx, 1, AffinityKey("pck", "sess-2"), time.Minute))

	// The TTL is sliding but a lookup only writes when less than half of it
	// is left.
	mr.SetTTL(store, 10*time.Second)
	a.Lookup(ctx, 1, key, time.Minute)
	assert.Greater(t, mr.TTL(store), 50*time.Second, "nearly expired: renewed")

	mr.SetTTL(store, 59*time.Second)
	a.Lookup(ctx, 1, key, time.Minute)
	assert.LessOrEqual(t, mr.TTL(store), 59*time.Second, "plenty left: untouched")

	// An idle binding expires and stops steering.
	mr.FastForward(2 * time.Minute)
	assert.Equal(t, int64(0), a.Lookup(ctx, 1, key, time.Minute))

	// Guards: nothing is bound for a missing key, provider or account.
	require.NoError(t, a.Bind(ctx, 1, "", 42, time.Minute))
	require.NoError(t, a.Bind(ctx, 0, key, 42, time.Minute))
	require.NoError(t, a.Bind(ctx, 1, key, 0, time.Minute))
	assert.Equal(t, int64(0), a.Lookup(ctx, 1, key, time.Minute))
}

func TestAccountAffinity_TTLIsClamped(t *testing.T) {
	mr, a := newAffinityRedis(t)
	ctx := context.Background()
	key := AffinityKey("sid", "s")
	require.NoError(t, a.Bind(ctx, 1, key, 7, 0))
	assert.GreaterOrEqual(t, mr.TTL(affinityRedisKey(1, key)), 25*time.Second, "a zero TTL would drop the binding at once")
}

func TestAccountAffinity_RedisOutageFallsBackToProcessBindings(t *testing.T) {
	mr, a := newAffinityRedis(t)
	ctx := context.Background()
	key := AffinityKey("uid", "u")
	require.NoError(t, a.Bind(ctx, 1, key, 42, time.Minute))

	mr.Close()
	// The failing read degrades to memory, where nothing is bound yet.
	assert.Equal(t, int64(0), a.Lookup(ctx, 1, key, time.Minute))
	assert.True(t, a.useMemory())

	// On a store whose first call after the outage is a write, the failing
	// write binds in process and reports the error.
	b := NewAccountAffinity(a.rdb)
	require.Error(t, b.Bind(ctx, 1, key, 44, time.Minute))
	assert.Equal(t, int64(44), b.Lookup(ctx, 1, key, time.Minute))
}

func TestAccountAffinity_ProcessStoreIsBounded(t *testing.T) {
	a := NewAccountAffinity(nil)
	ctx := context.Background()
	for i := 0; i < affinityMemCap+500; i++ {
		require.NoError(t, a.Bind(ctx, 1, AffinityKey("pck", strconv.Itoa(i)), int64(i+1), time.Minute))
	}
	a.mem.mu.Lock()
	size := len(a.mem.binding)
	a.mem.mu.Unlock()
	assert.LessOrEqual(t, size, affinityMemCap, "the fallback map must never grow past its cap")
	// The 500 oldest bindings made room for the 500 newest ones.
	assert.Equal(t, int64(0), a.Lookup(ctx, 1, AffinityKey("pck", "0"), time.Minute))
	assert.Equal(t, int64(affinityMemCap+500), a.Lookup(ctx, 1, AffinityKey("pck", strconv.Itoa(affinityMemCap+499)), time.Minute))

	// A hit counts as a use: the binding that stayed active survives the
	// pressure that evicts the idle ones.
	active := AffinityKey("pck", "active")
	require.NoError(t, a.Bind(ctx, 1, active, 7, time.Minute))
	for i := 0; i < affinityMemCap/2; i++ {
		a.Lookup(ctx, 1, active, time.Minute)
		require.NoError(t, a.Bind(ctx, 1, AffinityKey("pck", "n"+strconv.Itoa(i)), 1, time.Minute))
	}
	assert.Equal(t, int64(7), a.Lookup(ctx, 1, active, time.Minute))

	// An expired binding reads as absent and frees its slot on the read.
	short := AffinityKey("pck", "short")
	require.NoError(t, a.Bind(ctx, 1, short, 5, time.Second))
	a.mem.mu.Lock()
	size = len(a.mem.binding)
	a.mem.mu.Unlock()
	time.Sleep(1100 * time.Millisecond)
	assert.Equal(t, int64(0), a.Lookup(ctx, 1, short, time.Minute))
	a.mem.mu.Lock()
	assert.Equal(t, size-1, len(a.mem.binding))
	a.mem.mu.Unlock()
}

func TestAccountAffinity_BindAsyncOutlivesTheRequest(t *testing.T) {
	_, a := newAffinityRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	key := AffinityKey("key", "k")
	a.BindAsync(ctx, 1, key, 9, time.Minute)
	cancel() // the client hung up right after settlement
	require.Eventually(t, func() bool {
		return a.Lookup(context.Background(), 1, key, time.Minute) == 9
	}, 3*time.Second, 10*time.Millisecond)

	// Guards: nothing to bind, nothing happens.
	a.BindAsync(ctx, 1, "", 9, time.Minute)
}

func TestContextWithAffinity(t *testing.T) {
	ctx := context.Background()
	assert.Equal(t, "", AffinityKeyFrom(ctx))
	same := ContextWithAffinity(ctx, "")
	assert.Equal(t, "", AffinityKeyFrom(same), "an empty key adds nothing")
	with := ContextWithAffinity(ctx, "pck:abc")
	assert.Equal(t, "pck:abc", AffinityKeyFrom(with))
}
