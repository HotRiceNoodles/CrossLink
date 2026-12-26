package domain

import "github.com/crosslink/pkg/token"

// EstimateOutputTokens rough-estimates the output tokens of a chat completion
// from what it carries — every choice's content, reasoning and tool calls — in
// one pass over the whole response. It is what the gateway books for an
// upstream that reports no completion_tokens; a response that generated
// nothing estimates to 0.
func EstimateOutputTokens(resp *OpenAIResponse) int {
	if resp == nil {
		return 0
	}
	var tally token.Tally
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		tally.Add(ContentText(msg.Content))
		tally.Add(msg.ReasoningText())
		tally.Add(msg.Refusal)
		for _, tc := range msg.ToolCalls {
			tally.Add(tc.Function.Name)
			tally.Add(tc.Function.Arguments)
		}
	}
	return tally.Estimate()
}
