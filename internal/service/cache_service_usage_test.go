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

func TestCacheService_Set_AnthropicAndOpenAIUsageConsistency(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	svc := NewCacheService(rdb, nil, config.CacheConfig{Enabled: true, DefaultTTL: time.Minute, MaxBodySize: 1 << 20})
	ctx := context.Background()

	// 1. OpenAI: prompt_tokens already includes cached_tokens (1000 total, 600 cached).
	oaiBody := []byte(`{"id":"chatcmpl-1","usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":600}}}`)
	require.NoError(t, svc.Set(ctx, "k-oai", "gpt-4o", "/v1/chat/completions", oaiBody, time.Minute, 0.01, 0.03, 0, 0, 0, 0, nil))
	entry, ok := svc.Get(ctx, "k-oai")
	require.True(t, ok)
	assert.Equal(t, 1000, entry.InputTokens)
	assert.Equal(t, 50, entry.OutputTokens)

	// 2. Anthropic: input_tokens excludes cache_read + cache_creation (1000 + 600 + 200 = 1800 total).
	anthBody := []byte(`{"id":"msg_1","usage":{"input_tokens":1000,"output_tokens":50,"cache_read_input_tokens":600,"cache_creation_input_tokens":200}}`)
	require.NoError(t, svc.Set(ctx, "k-anth", "claude-sonnet-4", "/v1/messages", anthBody, time.Minute, 0.01, 0.03, 0, 0, 0, 0, nil))
	entry, ok = svc.Get(ctx, "k-anth")
	require.True(t, ok)
	assert.Equal(t, 1800, entry.InputTokens)
	assert.Equal(t, 50, entry.OutputTokens)

	// 3. Anthropic with compaction iterations: sum across all iterations.
	compBody := []byte(`{"id":"msg_2","usage":{"input_tokens":100,"output_tokens":20,"iterations":[{"type":"compaction","input_tokens":500,"output_tokens":40,"cache_read_input_tokens":100},{"type":"message","input_tokens":100,"output_tokens":20,"cache_read_input_tokens":50,"cache_creation_input_tokens":10}]}}`)
	require.NoError(t, svc.Set(ctx, "k-comp", "claude-sonnet-4", "/v1/messages", compBody, time.Minute, 0.01, 0.03, 0, 0, 0, 0, nil))
	entry, ok = svc.Get(ctx, "k-comp")
	require.True(t, ok)
	assert.Equal(t, 760, entry.InputTokens) // (500+100) + (100+50+10)
	assert.Equal(t, 60, entry.OutputTokens) // 40 + 20
}
