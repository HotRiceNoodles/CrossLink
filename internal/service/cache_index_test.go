package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newIndexedCache(t *testing.T) (*CacheService, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewCacheService(rdb, nil, config.CacheConfig{Enabled: true, DefaultTTL: time.Minute, MaxBodySize: 1 << 20}), rdb
}

func TestCacheService_IndexKeepsOnlyEntriesThatMayBeAlive(t *testing.T) {
	t.Parallel()
	svc, rdb := newIndexedCache(t)
	ctx := context.Background()
	body := []byte(`{"choices":[]}`)

	// An entry whose lifetime is over leaves the index with the next write.
	require.NoError(t, svc.Set(ctx, "cl:cache:short", "m", "/v1/chat/completions", body, 20*time.Millisecond, 0, 0, 0, 0, 0, 0, nil))
	// Index scores are whole seconds: wait until the short entry's second is past.
	time.Sleep(1500 * time.Millisecond)
	require.NoError(t, svc.Set(ctx, "cl:cache:live", "m", "/v1/chat/completions", body, time.Minute, 0, 0, 0, 0, 0, 0, nil))

	members, err := rdb.ZRange(ctx, cacheIndexPrefix+"m", 0, -1).Result()
	require.NoError(t, err)
	require.Equal(t, []string{"cl:cache:live"}, members)

	ttl, err := rdb.TTL(ctx, cacheIndexPrefix+"m").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, 50*time.Second, "the index must outlive its live entry")
}

func TestCacheService_IndexKeepsItsLongestLivedEntry(t *testing.T) {
	t.Parallel()
	svc, rdb := newIndexedCache(t)
	ctx := context.Background()
	body := []byte(`{"choices":[]}`)

	require.NoError(t, svc.Set(ctx, "cl:cache:long", "m", "/v1/chat/completions", body, time.Hour, 0, 0, 0, 0, 0, 0, nil))
	require.NoError(t, svc.Set(ctx, "cl:cache:brief", "m", "/v1/chat/completions", body, time.Second, 0, 0, 0, 0, 0, 0, nil))

	ttl, err := rdb.TTL(ctx, cacheIndexPrefix+"m").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, 50*time.Minute, "a shorter later write must not cut the index below its longest-lived entry")
}

func TestCacheService_FlushByModelDropsIndexedEntries(t *testing.T) {
	t.Parallel()
	svc, _ := newIndexedCache(t)
	ctx := context.Background()
	body := []byte(`{"choices":[]}`)
	const n = 1201 // more than one flush batch

	for i := 0; i < n; i++ {
		require.NoError(t, svc.Set(ctx, fmt.Sprintf("cl:cache:m%d", i), "m", "/v1/chat/completions", body, time.Minute, 0, 0, 0, 0, 0, 0, nil))
	}
	require.NoError(t, svc.Set(ctx, "cl:cache:other", "other", "/v1/chat/completions", body, time.Minute, 0, 0, 0, 0, 0, 0, nil))

	require.Equal(t, n, svc.FlushByModel(ctx, "m"))

	for i := 0; i < n; i++ {
		_, ok := svc.Get(ctx, fmt.Sprintf("cl:cache:m%d", i))
		require.False(t, ok, "entry %d must be gone", i)
	}
	_, ok := svc.Get(ctx, "cl:cache:other")
	require.True(t, ok, "another model's entry is not touched")
}

func TestCacheService_FlushByModelDrainsLegacyIndex(t *testing.T) {
	t.Parallel()
	svc, rdb := newIndexedCache(t)
	ctx := context.Background()

	// What a version before the sorted index leaves behind: entries listed
	// in a SET under the old name.
	for _, k := range []string{"cl:cache:old1", "cl:cache:old2"} {
		require.NoError(t, rdb.Set(ctx, k, `{"model":"m"}`, time.Minute).Err())
		require.NoError(t, rdb.SAdd(ctx, legacyCacheIndexPrefix+"m", k).Err())
	}
	require.NoError(t, svc.Set(ctx, "cl:cache:new", "m", "/v1/chat/completions", []byte(`{"choices":[]}`), time.Minute, 0, 0, 0, 0, 0, 0, nil))

	require.Equal(t, 3, svc.FlushByModel(ctx, "m"))

	for _, k := range []string{"cl:cache:old1", "cl:cache:old2", "cl:cache:new"} {
		exists, err := rdb.Exists(ctx, k).Result()
		require.NoError(t, err)
		require.Zero(t, exists, "%s must be gone", k)
	}
	exists, err := rdb.Exists(ctx, legacyCacheIndexPrefix+"m").Result()
	require.NoError(t, err)
	require.Zero(t, exists)
}
