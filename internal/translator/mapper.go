package translator

import (
	"crypto/rand"
	"encoding/hex"
)

func generateMessageID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "msg_" + hex.EncodeToString(b)
}

// generateReasoningID synthesizes a reasoning item's id (rs_ prefix, as the
// Responses API numbers them).
func generateReasoningID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "rs_" + hex.EncodeToString(b)
}

var finishReasonMap = map[string]string{
	"stop":   "end_turn",
	"length": "max_tokens",
	// Phase-2 refusal fidelity: content_filter is the openai-internal pair of
	// an anthropic refusal — mapping it to end_turn made a refused answer
	// indistinguishable from a normal completion on the anthropic-inbound
	// round trip.
	"content_filter": "refusal",
	"tool_calls":     "tool_use",
	// The legacy name of a tool call (the old `functions` API): a turn that
	// ended on one is a tool_use turn like any other.
	"function_call": "tool_use",
}

func finishReasonToStopReason(reason string) string {
	if v, ok := finishReasonMap[reason]; ok {
		return v
	}
	return "end_turn"
}

// stopReasonFor maps an OpenAI finish_reason onto the Anthropic stop_reason of
// a turn that carried tool calls (hasToolCalls). The two travel together on the
// Anthropic wire: a response with tool_use content blocks has stop_reason
// "tool_use" — clients such as Claude Code dispatch tools on that value, and a
// tool_use block left under end_turn makes the next turn fail for lacking its
// tool_result. Upstreams do not all name it: Gemini reports STOP for a function
// call, and a stream can end with no finish_reason at all, so an end_turn
// mapping becomes tool_use. max_tokens and refusal keep their meaning — a
// truncated tool call must still surface as truncated.
func stopReasonFor(finishReason string, hasToolCalls bool) string {
	stop := finishReasonToStopReason(finishReason)
	if hasToolCalls && stop == "end_turn" {
		return "tool_use"
	}
	return stop
}
