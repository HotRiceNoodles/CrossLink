package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// The translated Responses paths hand the engine KV prefix cache's write
// count (vLLM created_cache_tokens) to the usage row the way they hand the
// cache-read count.
func TestResponsesUsageContext_CarriesEngineCacheCreatedTokens(t *testing.T) {
	t.Parallel()

	// Non-stream: read off the translated response.
	nonStream, _ := gin.CreateTestContext(httptest.NewRecorder())
	setResponsesUsageFromResponse(nonStream, &domain.ResponsesResponse{Usage: domain.ResponsesUsage{
		InputTokensDetails:       &domain.ResponsesInputTokensDetails{CachedTokens: 2304},
		EngineCacheCreatedTokens: 696,
	}})
	assert.Equal(t, 2304, nonStream.GetInt("cache_read_tokens"))
	assert.Equal(t, 696, nonStream.GetInt(engineCacheCreatedKey))

	// Stream: read off the upstream's rebuilt usage frames.
	stream, _ := gin.CreateTestContext(httptest.NewRecorder())
	setUsageCacheCtx(stream, domain.OpenAIUsage{PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: 2304, CreatedCacheTokens: 696}})
	assert.Equal(t, 2304, stream.GetInt("cache_read_tokens"))
	assert.Equal(t, 696, stream.GetInt(engineCacheCreatedKey))

	// An upstream that reports none leaves nothing to record.
	none, _ := gin.CreateTestContext(httptest.NewRecorder())
	setUsageCacheCtx(none, domain.OpenAIUsage{PromptTokens: 10})
	assert.Equal(t, 0, none.GetInt(engineCacheCreatedKey))
}
