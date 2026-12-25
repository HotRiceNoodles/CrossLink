package translator

import (
	"encoding/json"
	"strings"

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
		StopReason:   stopReasonFor(finishReason, len(toolCalls) > 0),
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
	var details *domain.AnthropicOutputTokensDetails
	if d := u.CompletionTokensDetails; d != nil {
		details = outputTokensDetails(d.ReasoningTokens, u.CompletionTokens)
	}
	return domain.AnthropicUsage{
		InputTokens:              uncachedInput,
		OutputTokens:             u.CompletionTokens,
		CacheReadInputTokens:     cacheRead,
		CacheCreationInputTokens: cacheCreation,
		CacheCreation:            u.AnthropicCacheCreation,
		OutputTokensDetails:      details,
		Iterations:               append([]domain.AnthropicUsageIteration(nil), u.AnthropicIterations...),
	}
}

// outputTokensDetails is the Messages API usage.output_tokens_details for an
// output-token total: thinking is the share an OpenAI-shaped usage reports as
// completion_tokens_details.reasoning_tokens. Nil when there is none to
// report. The share is capped at the total — the API documents thinking_tokens
// as always ≤ output_tokens, whatever an upstream counted.
func outputTokensDetails(thinking, outputTokens int) *domain.AnthropicOutputTokensDetails {
	if thinking <= 0 {
		return nil
	}
	if outputTokens > 0 && thinking > outputTokens {
		thinking = outputTokens
	}
	return &domain.AnthropicOutputTokensDetails{ThinkingTokens: thinking}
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

// jsonString returns the arguments as a tool_use input: a JSON object, and
// "{}" whenever they are not one. A tool_use input always has to be a JSON
// object, and the document carrying it has to marshal. Arguments cut by
// max_tokens are half a JSON document: they used to be copied in verbatim,
// so the response would not marshal and the client got a 500 "marshal
// failed" for an answer the upstream did give — and replayed in a later
// turn's history, the assistant message lost its whole content to the same
// dropped marshal error.
func jsonString(s string) []byte {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return []byte(trimmed)
	}
	return []byte("{}")
}
