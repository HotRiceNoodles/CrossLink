package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// LoopFingerprintResult is the request-side loop signal recorded on a usage
// row (usage_logs.prompt_hash / usage_logs.loop_depth). Depth > 1 means the
// conversation ends with a run of identical assistant-authored items — the
// signature of a tool-looping model call — and the value is how long that run
// is, so repeated identical requests produce comparable rows without ever
// storing the conversation content itself. (The compute function is
// LoopFingerprint; this type only carries its result — Go cannot have both
// under one name.)
type LoopFingerprintResult struct {
	// Hash is the sha256 hex of the request body with the volatile top-level
	// keys removed: the same client resending the same request gets the same
	// hash even when stream / user / tracing metadata differ. "" when the
	// body is not a JSON object.
	Hash string
	// Depth counts the identical assistant-authored items closing the
	// conversation: 1 = a single (non-repeated) trailing assistant item,
	// 0 = no assistant output at all (or nothing fingerprintable), capped
	// at 99 so a runaway loop cannot push arbitrary integers into the row.
	Depth int
}

// loopFingerprintMaxBody is the size past which the body is no longer
// dissected on the billing path (the fingerprint runs synchronously before
// the WAL write): oversized bodies hash their raw bytes and record no depth.
const loopFingerprintMaxBody = 1 << 20

// loopFingerprintMaxDepth matches the column's practical ceiling; longer runs
// are clamped here rather than inflating the row.
const loopFingerprintMaxDepth = 99

// volatileTopLevelKeys differ between resends of the same logical request
// (streaming mode, caller identity, tracing metadata) and must not move the
// fingerprint — the client retrying with stream flipped is the same request.
var volatileTopLevelKeys = map[string]bool{
	"stream":           true,
	"stream_options":   true,
	"user":             true,
	"metadata":         true,
	"prompt_cache_key": true,
	"x_context":        true,
}

// LoopFingerprint computes the loop signals of a gateway request body. It
// only parses the top-level keys it needs — never a full deep copy of the
// body — so it stays cheap enough for the synchronous billing path.
func LoopFingerprint(body []byte) LoopFingerprintResult {
	if len(body) == 0 {
		return LoopFingerprintResult{}
	}
	if len(body) > loopFingerprintMaxBody {
		// Too big to dissect cheaply: raw-byte hash keeps identical oversized
		// requests colliding (their volatile keys just count as part of the
		// identity), without paying a parse.
		sum := sha256.Sum256(body)
		return LoopFingerprintResult{Hash: hex.EncodeToString(sum[:])}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		// Not a JSON object (array, string, null…) — nothing to fingerprint.
		return LoopFingerprintResult{}
	}
	clean := make(map[string]json.RawMessage, len(top))
	for k, v := range top {
		if !volatileTopLevelKeys[k] {
			clean[k] = v
		}
	}
	b, err := json.Marshal(clean) // map keys marshal in sorted order: stable
	if err != nil {
		return LoopFingerprintResult{}
	}
	sum := sha256.Sum256(b)
	return LoopFingerprintResult{
		Hash:  hex.EncodeToString(sum[:]),
		Depth: loopDepth(top),
	}
}

// loopDepth counts how many identical assistant-authored items close the
// conversation array (top-level messages for OpenAI chat / Anthropic,
// top-level input for the Responses API). Non-assistant items interleaved in
// the run (tool results, user turns) are skipped, not counted.
func loopDepth(top map[string]json.RawMessage) int {
	items := conversationItems(top)
	if len(items) == 0 {
		return 0
	}
	last := -1
	var lastCanon string
	for i := len(items) - 1; i >= 0; i-- {
		if canon, ok := assistantItemCanonical(items[i]); ok {
			last, lastCanon = i, canon
			break
		}
	}
	if last < 0 {
		return 0
	}
	// 1 (the last item itself) + the run of identical predecessors.
	depth := 1
	for i := last - 1; i >= 0 && depth < loopFingerprintMaxDepth; i-- {
		canon, ok := assistantItemCanonical(items[i])
		if !ok {
			continue // tool result / user turn inside the run: skip
		}
		if canon != lastCanon {
			break
		}
		depth++
	}
	return depth
}

// conversationItems returns the conversation array's items, or nil when the
// body carries neither a messages nor an input array (or it is not an array).
func conversationItems(top map[string]json.RawMessage) []json.RawMessage {
	raw, ok := top["messages"]
	if !ok {
		raw, ok = top["input"]
		if !ok {
			return nil
		}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	return items
}

// assistantItemCanonical reports whether a conversation item is
// assistant-authored (an assistant message, or a Responses API function_call)
// and returns its id-free canonical form: the fields that a model repeating
// itself reproduces byte-for-byte (text, tool names, normalized arguments),
// with the per-generation fields (tool-call ids, block indexes, thinking
// signatures) left out so they cannot mask or fake a loop.
func assistantItemCanonical(raw json.RawMessage) (string, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", false
	}
	if role, ok := rawStringField(m, "role"); ok && role == "assistant" {
		return assistantMessageCanonical(m), true
	}
	if typ, ok := rawStringField(m, "type"); ok && typ == "function_call" {
		return responsesFunctionCallCanonical(m), true
	}
	return "", false
}

// assistantMessageCanonical folds an assistant message into
// ["assistant", text, [[name, args]…]]: string content as-is, array content
// by concatenating its text parts, plus the tool-call list in order.
func assistantMessageCanonical(m map[string]json.RawMessage) string {
	text := ""
	tools := openAIToolCalls(m)
	if content, ok := m["content"]; ok {
		text = assistantText(content)
		tools = append(tools, anthropicToolUses(content)...)
	}
	return marshalCanonical([]any{"assistant", text, tools})
}

// responsesFunctionCallCanonical folds a Responses API function_call item
// (no role) into ["function_call", name, args].
func responsesFunctionCallCanonical(m map[string]json.RawMessage) string {
	name, _ := rawStringField(m, "name")
	args, _ := rawStringField(m, "arguments")
	return marshalCanonical([]any{"function_call", name, normalizeArgString(args)})
}

// assistantText extracts a message's text: a string content, or the `text`
// fields of its content-array parts in order. Tool-use, thinking and refusal
// blocks carry no text field and contribute nothing.
func assistantText(content json.RawMessage) string {
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		var pm map[string]json.RawMessage
		if err := json.Unmarshal(p, &pm); err != nil {
			continue
		}
		if t, ok := rawStringField(pm, "text"); ok {
			b.WriteString(t)
		}
	}
	return b.String()
}

// openAIToolCalls returns an OpenAI chat message's tool calls as canonical
// [name, arguments] pairs in order. tool_calls[].id is deliberately dropped.
func openAIToolCalls(m map[string]json.RawMessage) [][]string {
	raw, ok := m["tool_calls"]
	if !ok {
		return nil
	}
	var calls []json.RawMessage
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil
	}
	var out [][]string
	for _, cr := range calls {
		var cm map[string]json.RawMessage
		if err := json.Unmarshal(cr, &cm); err != nil {
			continue
		}
		var fn map[string]json.RawMessage
		if err := json.Unmarshal(cm["function"], &fn); err != nil {
			continue
		}
		name, _ := rawStringField(fn, "name")
		args, _ := rawStringField(fn, "arguments")
		out = append(out, []string{name, normalizeArgString(args)})
	}
	return out
}

// anthropicToolUses returns an Anthropic content array's tool_use blocks as
// canonical [name, arguments] pairs in order. tool_use.id is dropped.
func anthropicToolUses(content json.RawMessage) [][]string {
	var parts []json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil {
		return nil
	}
	var out [][]string
	for _, p := range parts {
		var pm map[string]json.RawMessage
		if err := json.Unmarshal(p, &pm); err != nil {
			continue
		}
		if typ, ok := rawStringField(pm, "type"); !ok || typ != "tool_use" {
			continue
		}
		name, _ := rawStringField(pm, "name")
		out = append(out, []string{name, normalizeArgRaw(pm["input"])})
	}
	return out
}

// normalizeArgString canonicalizes a tool-call argument carried as a JSON
// string (OpenAI `arguments`): JSON parses are compacted with the key order
// kept as emitted — the same model repeating the same call keeps its key
// order, so compaction compares semantics without re-sorting — anything else
// compares as the trimmed raw text.
func normalizeArgString(s string) string {
	trimmed := strings.TrimSpace(s)
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err != nil {
		return trimmed
	}
	return buf.String()
}

// normalizeArgRaw canonicalizes a tool-call argument carried as a JSON value
// (Anthropic `input`): compacted when valid, trimmed raw text otherwise.
func normalizeArgRaw(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return strings.TrimSpace(string(raw))
	}
	return buf.String()
}

func rawStringField(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func marshalCanonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
