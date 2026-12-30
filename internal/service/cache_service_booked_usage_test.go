package service

import (
	"context"
	"encoding/json"
	"strings"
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
		require.NoError(t, svc.Set(ctx, key, "m", "/v1/chat/completions", []byte(body), time.Minute, 0.01, 0.03, 0, 0, bookedIn, bookedOut, nil))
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

// An entry keeps the mapping's list prices behind the snapshot's effective
// ones, where a pricing rule priced the request that filled it — compressed
// answers too. Stored without them, the entry says nothing about them: its
// stored bytes are what they were before the list prices existed, so a HIT of
// an entry an earlier build wrote finds none.
func TestCacheService_Set_KeepsTheListPrices(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	svc := NewCacheService(rdb, nil, config.CacheConfig{Enabled: true, DefaultTTL: time.Minute, MaxBodySize: 1 << 20})
	ctx := context.Background()
	const usage = `"usage":{"prompt_tokens":12,"completion_tokens":4}`
	for _, tc := range []struct {
		name string
		body string
	}{
		{"as it is", `{"id":"chatcmpl-1",` + usage + `,"choices":[{"message":{"content":"ok"}}]}`},
		{"compressed", `{"id":"chatcmpl-2",` + usage + `,"choices":[{"message":{"content":"` + strings.Repeat("x", 6000) + `"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "k-priced-" + tc.name
			require.NoError(t, svc.Set(ctx, key, "m", "/v1/chat/completions", []byte(tc.body), time.Minute, 4, 8, 2, 8, 0, 0, nil))
			got, ok := svc.Get(ctx, key)
			require.True(t, ok)
			got.CachedAt = 0
			assert.Equal(t, CacheEntry{Model: "m", Endpoint: "/v1/chat/completions", Body: json.RawMessage(tc.body), Priced: true,
				InputTokens: 12, OutputTokens: 4, InputPrice: 4, OutputPrice: 8, ListInputPrice: 2, ListOutputPrice: 8}, *got,
				"the whole entry, minus the clock: the snapshot keeps its list prices")
		})
	}

	// No rule priced the route: nothing is said about list prices.
	require.NoError(t, svc.Set(ctx, "k-list", "m", "/v1/chat/completions", []byte(`{"id":"chatcmpl-3",`+usage+`}`), time.Minute, 2, 8, 0, 0, 0, 0, nil))
	stored, err := rdb.Get(ctx, "k-list").Bytes()
	require.NoError(t, err)
	assert.NotContains(t, string(stored), "list_input_price")
	assert.NotContains(t, string(stored), "list_output_price")
	got, ok := svc.Get(ctx, "k-list")
	require.True(t, ok)
	assert.Zero(t, got.ListInputPrice)
	assert.Zero(t, got.ListOutputPrice)

	// What a build before the list prices existed stored.
	const earlier = `{"id":"chatcmpl-4",` + usage + `}`
	require.NoError(t, rdb.Set(ctx, "k-earlier", `{"model":"m","endpoint":"/v1/chat/completions","cached_at":1,"body":`+earlier+`,"input_price":4,"output_price":8,"priced":true,"input_tokens":12,"output_tokens":4}`, time.Minute).Err())
	got, ok = svc.Get(ctx, "k-earlier")
	require.True(t, ok)
	assert.Equal(t, CacheEntry{Model: "m", Endpoint: "/v1/chat/completions", CachedAt: 1, Body: json.RawMessage(earlier), Priced: true,
		InputTokens: 12, OutputTokens: 4, InputPrice: 4, OutputPrice: 8}, *got)
}
