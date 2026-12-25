package domain

import (
	"testing"

	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
)

func TestEstimateOutputTokens_CoversEverythingGeneratedInOnePass(t *testing.T) {
	t.Parallel()

	content, thought, toolName, toolArgs := "The weather in Osaka is 18 degrees and sunny.", "I should look that up.", "get_weather", `{"city":"Osaka"}`
	resp := &OpenAIResponse{Choices: []OpenAIChoice{{Message: OpenAIMessage{
		Role: "assistant", Content: content, ReasoningContent: thought,
		ToolCalls: []OpenAIToolCall{{ID: "c1", Type: "function", Function: OpenAIFunctionCall{Name: toolName, Arguments: toolArgs}}},
	}}}}

	assert.Equal(t, token.Estimate(content+thought+toolName+toolArgs), EstimateOutputTokens(resp))
	assert.Positive(t, EstimateOutputTokens(resp))
}

func TestEstimateOutputTokens_NothingGeneratedIsZero(t *testing.T) {
	t.Parallel()

	assert.Zero(t, EstimateOutputTokens(nil))
	assert.Zero(t, EstimateOutputTokens(&OpenAIResponse{}))
	assert.Zero(t, EstimateOutputTokens(&OpenAIResponse{Choices: []OpenAIChoice{{Message: OpenAIMessage{Role: "assistant"}}}}),
		"a response that carries no text, reasoning or tool call generated nothing")
}
