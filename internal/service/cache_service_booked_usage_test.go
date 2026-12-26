package service

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An answer that carries no usage for a side was booked, on the request that
// got it, on the gateway's estimate. The entry takes that estimate for the
// side and says its counts are estimates; a side the answer does report is
// the entry's own, whatever the handler booked for it.
func TestCacheService_Set_MissingUsageComesFromWhatTheHandlerBooked(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	svc := NewCacheService(rdb, nil, config.CacheConfig{Enabled: true, DefaultTTL: time.Minute, MaxBodySize: 1 << 20})
	ctx := context.Background()
	store := func(key, body string, bookedIn, bookedOut int) CacheEntry {
		t.Helper()
		require.NoError(t, svc.Set(ctx, key, "m", "/v1/chat/completions", []byte(body), time.Minute, 0.01, 0.03, bookedIn, bookedOut))
		entry, ok := svc.Get(ctx, key)
		require.True(t, ok)
		return *entry
	}
	const noUsage = `{"id":"chatcmpl-1","choices":[{"message":{"content":"ok"}}]}`

	got := store("k-none", noUsage, 9, 4)
	assert.Equal(t, 9, got.InputTokens, "the input the request was booked on: its estimate")
	assert.Equal(t, 4, got.OutputTokens, "the output the request was booked on: its estimate")
	assert.True(t, got.TokensEstimated)

	got = store("k-output-missing", `{"id":"chatcmpl-2","usage":{"prompt_tokens":12}}`, 12, 7)
	assert.Equal(t, 12, got.InputTokens)
	assert.Equal(t, 7, got.OutputTokens, "the output the upstream left out is the estimate the request was booked on")
	assert.True(t, got.TokensEstimated)

	got = store("k-complete", `{"id":"chatcmpl-3","usage":{"prompt_tokens":12,"completion_tokens":4}}`, 900, 400)
	assert.Equal(t, 12, got.InputTokens, "a count the upstream reported is the entry's")
	assert.Equal(t, 4, got.OutputTokens)
	assert.False(t, got.TokensEstimated)

	got = store("k-nothing-booked", noUsage, 0, 0)
	assert.Equal(t, 0, got.InputTokens, "nothing booked, nothing to fill")
	assert.Equal(t, 0, got.OutputTokens)
	assert.False(t, got.TokensEstimated)
}
