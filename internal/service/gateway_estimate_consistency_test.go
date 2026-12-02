package service

import (
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
)

// The stream seed estimate must count every input text exactly once: a tool
// result's content used to be counted twice (once by ContentText, once more
// for role=tool), and replayed reasoning and tool-call names not at all.
func TestEstimateInputTokens_EachInputTextOnce(t *testing.T) {
	t.Parallel()

	toolResult := "The weather in Osaka is 18 degrees and sunny."
	req := &domain.OpenAIRequest{Messages: []domain.OpenAIMessage{
		{Role: "user", Content: "weather in Osaka?"},
		{Role: "assistant", Content: "", ReasoningContent: "I should call the weather tool.", ToolCalls: []domain.OpenAIToolCall{
			{ID: "c1", Type: "function", Function: domain.OpenAIFunctionCall{Name: "get_weather", Arguments: `{"city":"Osaka"}`}},
		}},
		{Role: "tool", ToolCallID: "c1", Content: toolResult},
	}}

	got := estimateInputTokens(req)
	want := token.Estimate("weather in Osaka?") +
		token.Estimate("I should call the weather tool.") +
		token.Estimate("get_weather") + token.Estimate(`{"city":"Osaka"}`) +
		token.Estimate(toolResult)
	assert.Equal(t, want, got)

	// A longer tool result moves the estimate by exactly its own size.
	longer := "A much longer tool result. " + toolResult
	req.Messages[2].Content = longer
	assert.Equal(t, want+token.Estimate(longer)-token.Estimate(toolResult), estimateInputTokens(req),
		"tool result content is counted once, not twice")
}
