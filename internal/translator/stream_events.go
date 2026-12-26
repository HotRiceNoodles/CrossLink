package translator

import (
	"encoding/json"

	"github.com/crosslink/internal/domain"
)

func buildMessageStart(msgID, model string, u domain.AnthropicUsage) domain.SSEEvent {
	usageMap := map[string]any{
		"input_tokens":  u.InputTokens,
		"output_tokens": u.OutputTokens,
	}
	if u.CacheReadInputTokens > 0 {
		usageMap["cache_read_input_tokens"] = u.CacheReadInputTokens
	}
	if u.CacheCreationInputTokens > 0 {
		usageMap["cache_creation_input_tokens"] = u.CacheCreationInputTokens
	}
	if u.CacheCreation != nil {
		usageMap["cache_creation"] = u.CacheCreation
	}
	data, _ := json.Marshal(map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"content":       []any{},
			"model":         model,
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         usageMap,
		},
	})
	return domain.SSEEvent{Event: "message_start", Data: data}
}

func contentBlockStart(index int) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_start",
		"index": index,
		"content_block": map[string]any{
			"type": "text",
			"text": "",
		},
	})
	return domain.SSEEvent{Event: "content_block_start", Data: data}
}

func thinkingBlockStart(index int) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_start",
		"index": index,
		"content_block": map[string]any{
			"type":     "thinking",
			"thinking": "",
		},
	})
	return domain.SSEEvent{Event: "content_block_start", Data: data}
}

func thinkingBlockDelta(index int, text string) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{
			"type":     "thinking_delta",
			"thinking": text,
		},
	})
	return domain.SSEEvent{Event: "content_block_delta", Data: data}
}

// signatureBlockDelta emits the anthropic signature_delta event that closes a
// thinking block's signature (类二 M-C): the client needs it verbatim to echo
// the block back in later turns.
func signatureBlockDelta(index int, signature string) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{
			"type":      "signature_delta",
			"signature": signature,
		},
	})
	return domain.SSEEvent{Event: "content_block_delta", Data: data}
}

// redactedBlockStart re-emits a redacted_thinking content_block_start whose
// content_block object was carried verbatim (类二 M-C).
func redactedBlockStart(index int, contentBlock json.RawMessage) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":          "content_block_start",
		"index":         index,
		"content_block": contentBlock,
	})
	return domain.SSEEvent{Event: "content_block_start", Data: data}
}

func toolUseBlockStart(index int, id, name string) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_start",
		"index": index,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  name,
			"input": map[string]any{},
		},
	})
	return domain.SSEEvent{Event: "content_block_start", Data: data}
}

func toolUseArgumentsDelta(index int, argsChunk string) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": argsChunk,
		},
	})
	return domain.SSEEvent{Event: "content_block_delta", Data: data}
}

func contentBlockDelta(index int, text string) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{
			"type": "text_delta",
			"text": text,
		},
	})
	return domain.SSEEvent{Event: "content_block_delta", Data: data}
}

// contentBlockDeltaCited is contentBlockDelta for a sentence the model cites:
// the delta carries its citations, as a Messages upstream sent them. Only ever
// emitted for a Messages client — the event is the Messages wire's own.
func contentBlockDeltaCited(index int, text string, citations json.RawMessage) domain.SSEEvent {
	data, err := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{
			"type":      "text_delta",
			"text":      text,
			"citations": citations,
		},
	})
	if err != nil {
		// Citations that are not JSON cannot be sent on: the sentence still goes.
		return contentBlockDelta(index, text)
	}
	return domain.SSEEvent{Event: "content_block_delta", Data: data}
}

func contentBlockStop(index int) domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type":  "content_block_stop",
		"index": index,
	})
	return domain.SSEEvent{Event: "content_block_stop", Data: data}
}

func messageDelta(stopReason string, stopSequence *string, u domain.AnthropicUsage, includeInput bool) domain.SSEEvent {
	usageMap := map[string]any{
		"output_tokens": u.OutputTokens,
	}
	if includeInput {
		usageMap["input_tokens"] = u.InputTokens
	}
	if u.CacheReadInputTokens > 0 {
		usageMap["cache_read_input_tokens"] = u.CacheReadInputTokens
	}
	if u.CacheCreationInputTokens > 0 {
		usageMap["cache_creation_input_tokens"] = u.CacheCreationInputTokens
	}
	if u.CacheCreation != nil {
		usageMap["cache_creation"] = u.CacheCreation
	}
	if len(u.Iterations) > 0 {
		usageMap["iterations"] = u.Iterations
	}
	if u.OutputTokensDetails != nil {
		usageMap["output_tokens_details"] = u.OutputTokensDetails
	}
	data, _ := json.Marshal(map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": stopSequence,
		},
		"usage": usageMap,
	})
	return domain.SSEEvent{Event: "message_delta", Data: data}
}

func messageStop() domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type": "message_stop",
	})
	return domain.SSEEvent{Event: "message_stop", Data: data}
}

// streamInterruptedError is the Anthropic-SSE truncation marker: a named error
// event clients can distinguish from a clean finish. Emitted by
// OnProviderDisconnect when the provider stream dropped mid-flight.
func streamInterruptedError() domain.SSEEvent {
	data, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "stream_interrupted",
			"message": "upstream stream ended unexpectedly",
		},
	})
	return domain.SSEEvent{Event: "error", Data: data}
}
