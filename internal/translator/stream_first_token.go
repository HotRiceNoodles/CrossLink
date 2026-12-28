package translator

import (
	"encoding/json"

	"github.com/crosslink/internal/domain"
)

// The time to first token — the usage row's first_token_ms — is the time until
// the first thing the model wrote reached the gateway. What counts as the
// model's writing is decided here, once, for every stream that records it: the
// gateway's /v1/responses lanes and the admin playground's, translated or
// passed through. The rules used to be the gateway handler's own; the
// playground's streams, a mirror of the handler's, recorded no first token.

// StreamDeltaWrote reports whether one chat-completions stream delta carries
// anything the model wrote: reply text, reasoning (under either of its wire
// names), a refusal, a tool call's name or arguments. The delta that opens a
// stream (the assistant's role, an empty content) carries nothing.
func StreamDeltaWrote(delta domain.OpenAIChunkDelta) bool {
	if delta.Content != "" || delta.ReasoningContent != "" || delta.Reasoning != "" || delta.Refusal != "" {
		return true
	}
	for i := range delta.ToolCalls {
		if delta.ToolCalls[i].Function.Name != "" || delta.ToolCalls[i].Function.Arguments != "" {
			return true
		}
	}
	return false
}

// responsesTextDelta names the delta events that stream one item's text.
var responsesTextDelta = map[string]bool{
	"response.output_text.delta":                true,
	"response.reasoning_text.delta":             true,
	"response.reasoning_summary_text.delta":     true,
	"response.refusal.delta":                    true,
	"response.custom_tool_call_input.delta":     true,
	"response.code_interpreter_call_code.delta": true,
}

// responsesArgumentsDelta names the delta events that stream a tool call's
// arguments.
var responsesArgumentsDelta = map[string]bool{
	"response.function_call_arguments.delta": true,
	"response.mcp_call_arguments.delta":      true,
}

// responsesDoneTextField names, for each done event that carries one complete
// text, the field it is in.
var responsesDoneTextField = map[string]string{
	"response.output_text.done":                "text",
	"response.reasoning_text.done":             "text",
	"response.reasoning_summary_text.done":     "text",
	"response.refusal.done":                    "refusal",
	"response.custom_tool_call_input.done":     "input",
	"response.code_interpreter_call_code.done": "code",
}

// responsesCallItems are the output items whose name the model chose: the
// first token of a tool-only stream is the tool's name, as it is for chat.
var responsesCallItems = map[string]bool{
	"function_call":    true,
	"custom_tool_call": true,
	"mcp_call":         true,
}

// ResponsesEventWrote reports whether one Responses stream event carries the
// model's writing: what it streams or completes as text — the reply, reasoning,
// a refusal, what went into a tool call — or, for a call item being added, the
// name the model gave it. The bookkeeping events before it (created,
// in_progress, empty items and parts, empty deltas) carry nothing.
//
// It reads the same leaves of the same events as the gateway's stream gate
// (the handler's extractGateLeaves); a test there keeps the two in step.
func ResponsesEventWrote(typ string, payload []byte) bool {
	if responsesTextDelta[typ] || responsesArgumentsDelta[typ] {
		var p struct {
			Delta string `json:"delta"`
		}
		return json.Unmarshal(payload, &p) == nil && p.Delta != ""
	}
	if field, ok := responsesDoneTextField[typ]; ok {
		return stringField(payload, field) != ""
	}
	switch typ {
	case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		return stringField(payload, "arguments") != ""
	case "response.content_part.done", "response.reasoning_summary_part.done":
		// A part carries its text under "text", or — a refusal — under "refusal".
		var p struct {
			Part map[string]json.RawMessage `json:"part"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return false
		}
		return nonEmptyJSONString(p.Part["text"]) || nonEmptyJSONString(p.Part["refusal"])
	case "response.output_item.done":
		var p struct {
			Item json.RawMessage `json:"item"`
		}
		return json.Unmarshal(payload, &p) == nil && itemWrote(p.Item)
	case "response.completed", "response.incomplete", "response.failed":
		// The terminal events carry the whole response.
		var p struct {
			Response struct {
				Output []json.RawMessage `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return false
		}
		for _, item := range p.Response.Output {
			if itemWrote(item) {
				return true
			}
		}
		return false
	case "response.output_item.added":
		var p struct {
			Item struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"item"`
		}
		return json.Unmarshal(payload, &p) == nil && p.Item.Name != "" && responsesCallItems[p.Item.Type]
	}
	return false
}

// itemWrote reports whether one output item holds something the model wrote: a
// message's text and refusals, a reasoning item's summary and raw text, what
// the model sent into a tool call — function and MCP arguments, a custom
// tool's input, the interpreter's code, the query or action of a hosted tool.
// What a tool answered is not the model's.
func itemWrote(item json.RawMessage) bool {
	var v map[string]json.RawMessage
	if json.Unmarshal(item, &v) != nil {
		return false
	}
	typ, _ := rawString(v["type"])
	switch typ {
	case "message", "":
		return partsWrote(v["content"], "text", "refusal")
	case "reasoning":
		return partsWrote(v["summary"], "text") || partsWrote(v["content"], "text")
	}
	for _, field := range []string{"arguments", "input", "code"} {
		if nonEmptyJSONString(v[field]) {
			return true
		}
	}
	return opensWith(v["action"], '{') || opensWith(v["queries"], '[')
}

// partsWrote reports whether any of an item's parts — its content, its summary
// — carries a non-empty string in one of the fields.
func partsWrote(group json.RawMessage, fields ...string) bool {
	var parts []map[string]json.RawMessage
	if json.Unmarshal(group, &parts) != nil {
		return false
	}
	for _, part := range parts {
		for _, field := range fields {
			if nonEmptyJSONString(part[field]) {
				return true
			}
		}
	}
	return false
}

// stringField reads the JSON string in one top-level field of a payload; ""
// when the payload does not parse, the field is absent or it is not a string.
func stringField(payload []byte, field string) string {
	var p map[string]json.RawMessage
	if json.Unmarshal(payload, &p) != nil {
		return ""
	}
	s, _ := rawString(p[field])
	return s
}

func nonEmptyJSONString(raw json.RawMessage) bool {
	s, ok := rawString(raw)
	return ok && s != ""
}

// rawString reads a JSON string value; false when it is absent or not a string.
func rawString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	return "", false
}

func opensWith(raw json.RawMessage, c byte) bool {
	return len(raw) > 0 && raw[0] == c
}
