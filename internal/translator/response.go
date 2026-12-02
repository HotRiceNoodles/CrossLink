package translator

import (
	"github.com/crosslink/internal/domain"
)

func OpenAIToAnthropic(resp *domain.OpenAIResponse, requestedModel string) (*domain.AnthropicResponse, error) {
	var content string
	var reasoningContent string
	var finishReason string
	var toolCalls []domain.OpenAIToolCall

	if len(resp.Choices) > 0 {
		content = domain.ContentText(resp.Choices[0].Message.Content)
		reasoningContent = resp.Choices[0].Message.ReasoningContent
		finishReason = resp.Choices[0].FinishReason
		toolCalls = resp.Choices[0].Message.ToolCalls
	}

	var contentBlocks []domain.ContentBlock
	if len(resp.ThinkingBlocks) > 0 {
		// 类二 M-B: carried thinking blocks (from the anthropic upstream response)
		// replay VERBATIM — signature intact — ahead of the rebuilt text/tool
		// blocks; the reasoningContent-derived synthesis (which has no signature)
		// is skipped in that case.
		rest := buildContentBlocks(content, "", toolCalls)
		contentBlocks = make([]domain.ContentBlock, 0, len(resp.ThinkingBlocks)+len(rest)+len(resp.AnthropicExtraBlocks))
		contentBlocks = append(contentBlocks, resp.ThinkingBlocks...)
		contentBlocks = append(contentBlocks, rest...)
		contentBlocks = append(contentBlocks, resp.AnthropicExtraBlocks...)
	} else {
		contentBlocks = buildContentBlocks(content, reasoningContent, toolCalls)
		if len(resp.AnthropicExtraBlocks) > 0 {
			contentBlocks = append(contentBlocks, resp.AnthropicExtraBlocks...)
		}
	}

	return &domain.AnthropicResponse{
		ID:           generateMessageID(),
		Type:         "message",
		Role:         "assistant",
		Content:      contentBlocks,
		Model:        requestedModel,
		StopReason:   finishReasonToStopReason(finishReason),
		StopSequence: nil,
		Usage:        buildAnthropicUsage(resp.Usage),
	}, nil
}

// buildAnthropicUsage converts internal OpenAI-shaped usage (where PromptTokens
// includes cache reads and writes) back into Anthropic Messages API semantics
// (where input_tokens excludes cache_read_input_tokens and
// cache_creation_input_tokens). When an Anthropic upstream returned compaction
// iterations, the original top-level usage is restored verbatim alongside them.
func buildAnthropicUsage(u domain.OpenAIUsage) domain.AnthropicUsage {
	if u.AnthropicTopLevelUsage != nil {
		out := *u.AnthropicTopLevelUsage
		if len(u.AnthropicIterations) > 0 {
			out.Iterations = append([]domain.AnthropicUsageIteration(nil), u.AnthropicIterations...)
		}
		return out
	}
	cacheRead := u.CacheReadTokens()
	cacheCreation := u.CacheCreationTokens
	uncachedInput := u.PromptTokens - cacheRead - cacheCreation
	if uncachedInput < 0 {
		uncachedInput = 0
	}
	return domain.AnthropicUsage{
		InputTokens:              uncachedInput,
		OutputTokens:             u.CompletionTokens,
		CacheReadInputTokens:     cacheRead,
		CacheCreationInputTokens: cacheCreation,
		CacheCreation:            u.AnthropicCacheCreation,
		Iterations:               append([]domain.AnthropicUsageIteration(nil), u.AnthropicIterations...),
	}
}

func buildContentBlocks(text, reasoningContent string, toolCalls []domain.OpenAIToolCall) []domain.ContentBlock {
	var blocks []domain.ContentBlock

	// Thinking block comes first if present — the anthropic wire keys the
	// reasoning text as "thinking" (not "text"); the pre-类二 code emitted a
	// "text"-keyed block that upstreams would reject/misread.
	if reasoningContent != "" {
		blocks = append(blocks, domain.ContentBlock{
			Type:     "thinking",
			Thinking: reasoningContent,
		})
	}

	if text != "" || len(toolCalls) == 0 {
		blocks = append(blocks, domain.ContentBlock{
			Type: "text",
			Text: text,
		})
	}

	for _, tc := range toolCalls {
		blocks = append(blocks, domain.ContentBlock{
			Type:  "tool_use",
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: jsonString(tc.Function.Arguments),
		})
	}

	return blocks
}

// jsonString returns the JSON string as-is, defaulting empty strings to "{}".
// This ensures tool_use arguments always have a valid JSON object.
func jsonString(s string) []byte {
	if s == "" {
		return []byte("{}")
	}
	return []byte(s)
}
