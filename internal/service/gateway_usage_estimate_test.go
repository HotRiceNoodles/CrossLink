package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// usagelessProvider answers with a fixed chat completion.
type usagelessProvider struct{ resp *domain.OpenAIResponse }

func (p *usagelessProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	cp := *p.resp
	return &cp, nil
}

func (p *usagelessProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}

func (p *usagelessProvider) Name() string { return "usageless" }

func estimateTestGateway(resp *domain.OpenAIResponse) *GatewayService {
	reg := provider.NewRegistry()
	reg.Register("usageless", &usagelessProvider{resp: resp})
	resolver := matrixResolver(reg, model.ProviderModel{
		ID: 91, ModelName: "mest", ProviderModel: "u-model", Weight: 1, Status: 1,
		Provider: model.Provider{Name: "usageless", Status: 1, ID: 91},
	})
	return NewGatewayService(resolver, reg, nil, nil, nil)
}

func estimateTestRequest() *domain.AnthropicRequest {
	return &domain.AnthropicRequest{Model: "mest", MaxTokens: 32, Messages: []domain.AnthropicMessage{
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"weather in Osaka?"}]`)},
	}}
}

// A non-stream answer the upstream returned without usage used to be booked
// 0/0 — free to the key, the team and every budget, although the upstream
// generated and billed it. It is now booked from an estimate, as the stream
// path and /v1/responses already did.
func TestGateway_Chat_BooksAnEstimateWhenTheUpstreamReportsNoUsage(t *testing.T) {
	t.Parallel()

	reply := &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{
		Role:    "assistant",
		Content: "The weather in Osaka is 18 degrees and sunny.",
		ToolCalls: []domain.OpenAIToolCall{{
			ID: "c1", Type: "function", Function: domain.OpenAIFunctionCall{Name: "get_weather", Arguments: `{"city":"Osaka"}`},
		}},
	}}}}
	req := estimateTestRequest()

	res, err := estimateTestGateway(reply).Chat(context.Background(), req, "", 0)
	require.NoError(t, err)

	openaiReq, err := translator.AnthropicToOpenAI(req, "")
	require.NoError(t, err)
	assert.Equal(t, estimateInputTokens(openaiReq), res.InputTokens, "input: the same seed the stream path starts from")
	assert.Equal(t, domain.EstimateOutputTokens(reply), res.OutputTokens, "output: one estimate over what came back")
	assert.Positive(t, res.InputTokens)
	assert.Positive(t, res.OutputTokens)
	assert.False(t, res.UsageFromUpstr, "an estimate is not the upstream's number")
}

// Control: an upstream that reports usage is booked exactly as it reported.
func TestGateway_Chat_BooksTheUpstreamNumbersWhenItReportsUsage(t *testing.T) {
	t.Parallel()

	reply := &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "18 degrees and sunny."}}},
		Usage:   domain.OpenAIUsage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
	}

	res, err := estimateTestGateway(reply).Chat(context.Background(), estimateTestRequest(), "", 0)
	require.NoError(t, err)

	assert.Equal(t, 7, res.InputTokens, "no estimate added on top of the upstream's count")
	assert.Equal(t, 3, res.OutputTokens)
	assert.True(t, res.UsageFromUpstr)
}
