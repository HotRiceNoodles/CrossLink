package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An Anthropic upstream reports prompt-cache writes split by TTL
// (usage.cache_creation.ephemeral_5m / ephemeral_1h). Both are part of
// cache_creation_input_tokens and of the billed input; the 1-hour share takes
// the 1-hour write premium. The usage row and the budget charge (the "cost"
// context value) must be that one number on both the stream and non-stream path.

// ttlSplitUsage is the internal usage an Anthropic-native upstream response
// folds into: 1000 input (400 cache reads, 300 cache writes, 100 of them 1h), 100 output.
func ttlSplitUsage() domain.OpenAIUsage {
	return domain.OpenAIUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
		PromptTokensDetails:    &domain.PromptTokensDetails{CachedTokens: 400},
		CacheCreationTokens:    300,
		AnthropicCacheCreation: &domain.AnthropicCacheCreation{Ephemeral5mInputTokens: 200, Ephemeral1hInputTokens: 100},
	}
}

type ttlSplitProvider struct{ fakeNonStreamProvider }

func (p *ttlSplitProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	p.calls++
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage:   ttlSplitUsage(),
	}, nil
}

func (p *ttlSplitProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Role: "assistant", Content: "ok"}}}}}
	u := ttlSplitUsage()
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{
		PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens,
		PromptTokensDetails: u.PromptTokensDetails, CacheCreationTokens: u.CacheCreationTokens,
		AnthropicCacheCreation: u.AnthropicCacheCreation,
	}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// ttlPricedModelRepo serves test-model at 0.01 in / 0.03 out per 1K.
type ttlPricedModelRepo struct{}

func (m *ttlPricedModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "test-model" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 1, ModelName: name, ProviderModel: "fake-model", Weight: 100, Priority: 1, Status: 1,
		InputPrice: 0.01, OutputPrice: 0.03,
		Provider: model.Provider{Name: "fake", Status: 1},
	}}, nil
}

func postMessagesTTL(t *testing.T, p provider.Provider, stream bool) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "log", `{"blocklist":["ZZZ_NO_MATCH_ZZZ"]}`)

	reg := provider.NewRegistry()
	reg.Register("fake", p)
	resolver := router.NewResolver(reg, &ttlPricedModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := &AnthropicHandler{
		svc:      service.NewGatewayService(resolver, nil, nil, nil, nil),
		resolver: resolver,
		usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)),
	}

	body := `{"model":"test-model","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`
	if stream {
		body = `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	h.HandleMessages(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	return c
}

func TestMessages_OneHourCacheWritesBilledAtThe1hPremium(t *testing.T) {
	t.Parallel()

	// 0.013 (list) - 0.0036 (reads at 10%) + 0.0005 (200 writes at 1.25x) + 0.001 (100 writes at 2x)
	const want = 0.0109
	require.InDelta(t, want, service.AnthropicCachePricing.CostWithTTL(1000, 100, 400, 300, 100, 0.01, 0.03).Cost, 1e-12)

	for _, tc := range []struct {
		name   string
		stream bool
	}{{"non-stream", false}, {"stream", true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := postMessagesTTL(t, &ttlSplitProvider{fakeNonStreamProvider{name: "retest"}}, tc.stream)

			assert.InDelta(t, want, c.GetFloat64("cost"), 1e-12, "the budget charge prices the 1-hour writes at 2x")
			assert.Equal(t, 1000, c.GetInt("input_tokens"), "input includes the cache writes exactly once")
			assert.Equal(t, 300, c.GetInt("cache_creation_tokens"))
			assert.Equal(t, 400, c.GetInt("cache_read_tokens"))
		})
	}
}
