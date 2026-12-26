package translator

import (
	"github.com/crosslink/internal/domain"
)

// AnthropicToOpenAIResponse translates an Anthropic Messages API response into OpenAI format.
func AnthropicToOpenAIResponse(resp *domain.AnthropicResponse) (*domain.OpenAIResponse, error) {
	var content string
	var reasoningContent string
	var toolCalls []domain.OpenAIToolCall

	// Thinking-fidelity carry (M-B): collect thinking/redacted_thinking blocks
	// as VALUES — the signature (and redacted data) bind to the block's
	// content, not to our serialization, so value-level preservation through
	// struct fields is sufficient and exact. reasoningContent text mapping
	// continues for openai-inbound clients.
	var thinkingBlocks []domain.ContentBlock
	// Phase-2 block fidelity: unrecognized-typed blocks (e.g. compaction
	// blocks under beta) carry their Raw bytes through the internal
	// representation instead of being silently dropped.
	var extraBlocks []domain.ContentBlock
	for _, block := range resp.Content {
		switch block.Type {
		case "thinking":
			reasoningContent += block.Thinking
			thinkingBlocks = append(thinkingBlocks, block)
		case "redacted_thinking":
			thinkingBlocks = append(thinkingBlocks, block)
		case "text":
			content += block.Text
		case "tool_use":
			toolCalls = append(toolCalls, domain.OpenAIToolCall{
				ID:   block.ID,
				Type: "function",
				Function: domain.OpenAIFunctionCall{
					Name:      block.Name,
					Arguments: toolCallArguments(block.Input),
				},
			})
		default:
			if len(block.Raw) > 0 {
				extraBlocks = append(extraBlocks, block)
			}
		}
	}

	finishReason := stopReasonToFinishReason(resp.StopReason)

	usage := translateAnthropicUsageToOpenAI(resp.Usage)

	return &domain.OpenAIResponse{
		ID:     resp.ID,
		Object: "chat.completion",
		Model:  resp.Model,
		Choices: []domain.OpenAIChoice{
			{
				Index: 0,
				Message: domain.OpenAIMessage{
					Role:             "assistant",
					Content:          content,
					ReasoningContent: reasoningContent,
					ToolCalls:        toolCalls,
				},
				FinishReason: finishReason,
			},
		},
		// Thinking-fidelity carry (M-B): thinking/redacted blocks ride to the
		// anthropic-facing response assembly (OpenAIToAnthropic), which emits
		// them verbatim (signature intact) instead of synthesizing
		// signature-less blocks from reasoningContent.
		ThinkingBlocks: thinkingBlocks,
		// Phase-2 block fidelity: unrecognized-typed blocks ride with their
		// Raw bytes for verbatim re-emission.
		AnthropicExtraBlocks: extraBlocks,
		// Same-protocol fidelity: a Messages client gets the answer back as the
		// upstream wrote it — its content array, how the turn ended and the
		// sequence that ended it — rather than what survives a round trip
		// through the OpenAI shape (AnthropicContent, AnthropicStopReason).
		AnthropicContent:      append([]domain.ContentBlock(nil), resp.Content...),
		AnthropicStopReason:   resp.StopReason,
		AnthropicStopSequence: resp.StopSequence,
		Usage:                 usage,
	}, nil
}

// translateAnthropicUsageToOpenAI folds Anthropic's split usage into the
// internal OpenAI/billing convention (PromptTokens includes cache read + write).
// When compaction iterations are present, Anthropic excludes compaction tokens
// from top-level counts, so billing sums across all iterations while preserving
// the original top-level usage for faithful Anthropic-facing round trips.
func translateAnthropicUsageToOpenAI(u domain.AnthropicUsage) domain.OpenAIUsage {
	uncachedIn := u.InputTokens
	cacheRead := u.CacheReadInputTokens
	cacheCreation := u.CacheCreationInputTokens
	outTokens := u.OutputTokens
	cacheCreationSplit := u.CacheCreation

	var topLevel *domain.AnthropicUsage
	if len(u.Iterations) > 0 {
		snap := u
		snap.Iterations = append([]domain.AnthropicUsageIteration(nil), u.Iterations...)
		topLevel = &snap

		uncachedIn, cacheRead, cacheCreation, outTokens = 0, 0, 0, 0
		var sum5m, sum1h int
		var iterHasSplit bool
		for _, it := range u.Iterations {
			uncachedIn += it.InputTokens
			cacheRead += it.CacheReadInputTokens
			cacheCreation += it.CacheCreationInputTokens
			outTokens += it.OutputTokens
			if it.CacheCreation != nil {
				iterHasSplit = true
				sum5m += it.CacheCreation.Ephemeral5mInputTokens
				sum1h += it.CacheCreation.Ephemeral1hInputTokens
			}
		}
		if iterHasSplit {
			cacheCreationSplit = &domain.AnthropicCacheCreation{
				Ephemeral5mInputTokens: sum5m,
				Ephemeral1hInputTokens: sum1h,
			}
		}
	}

	promptTotal := uncachedIn + cacheRead + cacheCreation
	var details *domain.PromptTokensDetails
	if cacheRead > 0 {
		details = &domain.PromptTokensDetails{CachedTokens: cacheRead}
	}
	// The reasoning share of output_tokens (Messages API
	// usage.output_tokens_details.thinking_tokens) is what an OpenAI-shaped
	// usage reports as completion_tokens_details.reasoning_tokens.
	var completion *domain.CompletionTokensDetails
	if d := u.OutputTokensDetails; d != nil && d.ThinkingTokens > 0 {
		completion = &domain.CompletionTokensDetails{ReasoningTokens: d.ThinkingTokens}
	}
	return domain.OpenAIUsage{
		PromptTokens:            promptTotal,
		CompletionTokens:        outTokens,
		CompletionTokensDetails: completion,
		TotalTokens:             promptTotal + outTokens,
		PromptTokensDetails:     details,
		CacheCreationTokens:     cacheCreation,
		AnthropicCacheCreation:  cacheCreationSplit,
		AnthropicIterations:     append([]domain.AnthropicUsageIteration(nil), u.Iterations...),
		AnthropicTopLevelUsage:  topLevel,
	}
}

var stopReasonToFinishReasonMap = map[string]string{
	"end_turn":      "stop",
	"max_tokens":    "length",
	"stop_sequence": "stop",
	"tool_use":      "tool_calls",
	// Phase-2 refusal fidelity (checklist §3 B 档 fallbacks 前置): an
	// upstream refusal must not round-trip into a normal end_turn — the
	// openai-internal pair of a refusal is content_filter.
	"refusal": "content_filter",
}

func stopReasonToFinishReason(reason string) string {
	if v, ok := stopReasonToFinishReasonMap[reason]; ok {
		return v
	}
	return "stop"
}
