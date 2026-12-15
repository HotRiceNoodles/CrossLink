package translator

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/crosslink/internal/domain"
)

// generateResponseID synthesizes a Responses API response id (resp_ prefix).
func generateResponseID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "resp_" + hex.EncodeToString(b)
}

// supportsResponses parses the model-level ExtraConfig flag.
// Exported so handlers can determine the 3A/3B dispatch without a struct change.
func SupportsResponses(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var flag struct {
		SupportsResponses bool `json:"supports_responses"`
	}
	_ = json.Unmarshal(raw, &flag)
	return flag.SupportsResponses
}

// ResponsesToOpenAI translates a Responses API request into the internal OpenAI
// request (3B path). Handles polymorphic input (string or []item) with full
// item-type mapping: message / function_call / function_call_output / reasoning.
func ResponsesToOpenAI(req *domain.ResponsesRequest) (*domain.OpenAIRequest, error) {
	out := &domain.OpenAIRequest{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		User:        req.User,
	}
	if req.MaxOutputTokens != nil {
		out.MaxTokens = req.MaxOutputTokens
	}

	// instructions → leading system message
	if req.Instructions != "" {
		out.Messages = append(out.Messages, domain.OpenAIMessage{
			Role:    "system",
			Content: req.Instructions,
		})
	}

	msgs, err := responsesInputToMessages(req.Input)
	if err != nil {
		return nil, err
	}
	out.Messages = append(out.Messages, msgs...)

	// tools (function) with strict passthrough
	if len(req.Tools) > 0 {
		out.Tools = make([]domain.OpenAITool, 0, len(req.Tools))
		for _, t := range req.Tools {
			if t.Type != "function" && t.Type != "" {
				continue
			}
			out.Tools = append(out.Tools, domain.OpenAITool{
				Type: "function",
				Function: domain.OpenAIFunctionDef{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
					Strict:      t.Strict,
				},
			})
		}
	}
	if req.ToolChoice != nil {
		out.ToolChoice = responsesToolChoiceToChat(req.ToolChoice)
	}

	// reasoning.effort → reasoning_effort
	if len(req.Reasoning) > 0 {
		var r struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(req.Reasoning, &r) == nil && r.Effort != "" {
			out.ReasoningEffort = r.Effort
		}
	}

	return out, nil
}

// responsesToolChoiceToChat maps a Responses tool_choice onto the chat one.
// The keywords (none / auto / required) are the same; a forced function is
// FLAT on Responses ({"type":"function","name":…}) and nested on chat
// ({"type":"function","function":{"name":…}}) — forwarding it as is left the
// upstream without a function name. Values already in the chat shape, and
// anything else, pass through untouched.
func responsesToolChoiceToChat(tc any) any {
	m, ok := tc.(map[string]any)
	if !ok || m["type"] != "function" {
		return tc
	}
	if _, nested := m["function"]; nested {
		return tc
	}
	name, _ := m["name"].(string)
	if name == "" {
		return tc
	}
	return map[string]any{"type": "function", "function": map[string]any{"name": name}}
}

// responsesInputToMessages maps polymorphic Responses input to OpenAI messages.
func responsesInputToMessages(raw json.RawMessage) ([]domain.OpenAIMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	// Case 1: input is a plain string.
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		// Only succeeds when raw is a JSON string.
		if len(raw) > 0 && raw[0] == '"' {
			return []domain.OpenAIMessage{{Role: "user", Content: asString}}, nil
		}
	}

	// Case 2: input is an array of items.
	var items []domain.ResponsesInputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("responses input must be string or array: %w", err)
	}

	var msgs []domain.OpenAIMessage
	// lastAssistant points at the assistant message the next function_call
	// items join: chat carries one turn's calls as ONE assistant message with
	// several tool_calls, and every tool result must answer that message.
	var lastAssistant *domain.OpenAIMessage
	for _, it := range items {
		switch it.Type {
		case "message", "":
			// A type-less item is an "easy input message": a bare {role, content}.
			role := it.Role
			if role == "" {
				role = "user"
			}
			msgs = append(msgs, domain.OpenAIMessage{
				Role:    role,
				Content: rawContentToAny(it.Content),
			})
			if role == "assistant" {
				lastAssistant = &msgs[len(msgs)-1]
			} else {
				lastAssistant = nil
			}
		case "function_call":
			call := domain.OpenAIToolCall{
				ID:   it.CallID,
				Type: "function",
				Function: domain.OpenAIFunctionCall{
					Name:      it.Name,
					Arguments: it.Arguments,
				},
			}
			// The calls of one turn: join the preceding assistant text message,
			// or the function_call items before this one.
			if lastAssistant != nil {
				lastAssistant.ToolCalls = append(lastAssistant.ToolCalls, call)
				break
			}
			msgs = append(msgs, domain.OpenAIMessage{Role: "assistant", ToolCalls: []domain.OpenAIToolCall{call}})
			lastAssistant = &msgs[len(msgs)-1]
		case "function_call_output":
			// output is a string, or an array of content parts.
			msgs = append(msgs, domain.OpenAIMessage{
				Role:       "tool",
				ToolCallID: it.CallID,
				Content:    rawContentToAny(it.Output),
			})
			lastAssistant = nil
		case "reasoning":
			// Dropped (best-effort; OpenAI has no standard reasoning input
			// message). It does not end the assistant turn: the item sits
			// before the call it belongs to, so one between two calls of the
			// same turn must not split them into two assistant messages — the
			// first would then reach the upstream without a tool message
			// answering it.
		}
	}
	return msgs, nil
}

// rawContentToAny returns a value suitable for OpenAIMessage.Content from a
// Responses message content field: a string stays a string; an array of parts
// becomes the chat parts (input_text / output_text → text, input_image →
// image_url, input_file → file), or a plain string when every part is text.
// nil → string "".
func rawContentToAny(raw json.RawMessage) any {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && raw[0] == '"' {
		return s
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL string          `json:"image_url"`
		File     json.RawMessage `json:"file"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	textOnly := true
	for _, p := range parts {
		if p.Type != "input_text" && p.Type != "output_text" && p.Type != "text" && p.Type != "summary_text" && p.Type != "refusal" {
			textOnly = false
			break
		}
	}
	if textOnly {
		var texts []string
		for _, p := range parts {
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "summary_text", "refusal":
			if p.Text != "" {
				out = append(out, map[string]any{"type": "text", "text": p.Text})
			}
		case "input_image":
			if p.ImageURL != "" {
				out = append(out, map[string]any{"type": "image_url", "image_url": map[string]any{"url": p.ImageURL}})
			}
		case "input_file":
			if len(p.File) > 0 {
				var file map[string]any
				if json.Unmarshal(p.File, &file) == nil {
					out = append(out, map[string]any{"type": "file", "file": file})
				}
			}
		}
	}
	if len(out) == 0 {
		return ""
	}
	return out
}

var finishReasonToResponsesStatus = map[string]string{
	"stop":           "completed",
	"tool_calls":     "completed",
	"length":         "incomplete",
	"content_filter": "incomplete",
}

// OpenAIToResponses translates an internal OpenAI response into a Responses API
// response (3B reverse path). choices[0] only; text → message item,
// tool_calls → function_call items (after the message item).
func OpenAIToResponses(resp *domain.OpenAIResponse, model string) *domain.ResponsesResponse {
	out := &domain.ResponsesResponse{
		ID:     generateResponseID(),
		Object: "response",
		Status: "completed",
		Model:  model,
		Usage:  ResponsesUsageFromOpenAI(resp.Usage),
	}
	if len(resp.Choices) == 0 {
		return out
	}
	ch := resp.Choices[0]
	if status, ok := finishReasonToResponsesStatus[ch.FinishReason]; ok {
		out.Status = status
	}

	// Text message item (only if there is text content).
	if text := domain.ContentText(ch.Message.Content); text != "" {
		out.Output = append(out.Output, domain.ResponsesOutputItem{
			Type:   "message",
			ID:     generateMessageID(),
			Role:   "assistant",
			Status: "completed",
			Content: []domain.ResponsesContentPart{{
				Type: "output_text",
				Text: text,
			}},
		})
	}
	// Function call items (one per tool call).
	for _, tc := range ch.Message.ToolCalls {
		out.Output = append(out.Output, domain.ResponsesOutputItem{
			Type:      "function_call",
			ID:        generateMessageID(),
			Status:    "completed",
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	return out
}

// ResponsesUsageFromOpenAI maps OpenAI usage fields to Responses usage.
func ResponsesUsageFromOpenAI(u domain.OpenAIUsage) domain.ResponsesUsage {
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	ru := domain.ResponsesUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  total,
		// 断点 D 修复(翻译半边):cache_creation 此前无域承载、无映射。
		CacheCreationTokens:   u.CacheCreationTokens,
		CacheCreation1hTokens: u.CacheCreation1hTokens(),
		// Internal observability: what the engine's KV prefix cache wrote.
		EngineCacheCreatedTokens: u.CreatedCacheTokens(),
	}
	// Prompt-cache reads are a subset of input_tokens in both protocols. The
	// normalized read count covers the standard cached_tokens AND the DeepSeek
	// dialect field; details are only emitted when there is something to report.
	if cached := u.CacheReadTokens(); cached > 0 {
		ru.InputTokensDetails = &domain.ResponsesInputTokensDetails{CachedTokens: cached}
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		ru.OutputTokensDetails = &domain.ResponsesOutputTokensDetails{ReasoningTokens: u.CompletionTokensDetails.ReasoningTokens}
	}
	return ru
}
