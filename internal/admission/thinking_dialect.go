package admission

import (
	"encoding/json"
	"sort"
	"strings"
)

// EnvelopeEnableThinking is the Params key the thinking switch rides once it
// is decided — the client's admitted enable_thinking, an admin override, or
// what the gateway derived from the client's thinking parameter or effort.
const EnvelopeEnableThinking = "dialect.enable_thinking"

// EnvelopeTopK is the Params key an Anthropic-inbound top_k rides when the
// route forwards it to an OpenAI-protocol upstream (extra_config.forward_top_k).
const EnvelopeTopK = "sampling.top_k"

// ThinkingEffortDialect names the thinking-switch form of upstreams that read
// the standard reasoning_effort — newer vLLM builds serving GLM: a low effort
// is no reasoning at all, any other effort is reasoning.
const ThinkingEffortDialect = "reasoning_effort"

// ThinkingDialects lists the wire forms a model mapping may declare for the
// thinking on/off switch (extra_config.thinking_dialect): where an
// OpenAI-protocol upstream reads it. The switch has no standard name. It
// follows the vendor — GLM and Ark take a top-level thinking object,
// DashScope a top-level enable_thinking — or, on a self-hosted server, the
// model family's chat template: vLLM and SGLang alike take it as a
// chat_template_kwargs entry, named thinking for the DeepSeek / Granite
// templates and enable_thinking for the Qwen / Gemma ones, while a GLM
// template on a newer vLLM reads reasoning_effort. A mapping that declares
// none keeps the default: the client's thinking parameter travels as it came.
var ThinkingDialects = map[string]bool{
	"chat_template_kwargs.thinking":        true,
	"chat_template_kwargs.enable_thinking": true,
	"enable_thinking":                      true,
	ThinkingEffortDialect:                  true,
}

// ThinkingSwitchTarget says where a dialect puts the switch on the wire: a
// top-level parameter (nested=false), or a kwarg of that name inside
// chat_template_kwargs (nested=true).
func ThinkingSwitchTarget(dialect string) (parent, name string, nested bool) {
	parent, name, nested = strings.Cut(dialect, ".")
	if nested && parent == "chat_template_kwargs" {
		return parent, name, true
	}
	return dialect, "", false
}

// ThinkingSwitch reads a client's thinking parameter as an on/off switch:
// Anthropic's {"type":"disabled"|"enabled"|"adaptive"} (the object shape GLM
// and Ark take on the chat surface) or a bare boolean. ok=false for anything
// else — absent, or a shape the gateway does not recognize, which is left to
// travel as it came for the upstream to judge.
func ThinkingSwitch(raw json.RawMessage) (on bool, ok bool) {
	if len(raw) == 0 || isJSONNull(raw) {
		return false, false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b, true
	}
	var obj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return false, false
	}
	switch obj.Type {
	case "disabled":
		return false, true
	case "enabled", "adaptive":
		return true, true
	}
	return false, false
}

// ThinkingEffort is the reasoning_effort that carries the switch on a
// ThinkingEffortDialect route.
func ThinkingEffort(on bool) string {
	if on {
		return "high"
	}
	return "low"
}

// EffortSwitch reads a client's reasoning_effort as a thinking on/off switch:
// low and none switch thinking off, any other effort switches it on — the
// other values say how hard to reason, not whether. ok=false when the client
// sent no effort, which decides nothing.
func EffortSwitch(effort string) (on bool, ok bool) {
	switch effort {
	case "":
		return false, false
	case "low", "none":
		return false, true
	}
	return true, true
}

// ThinkingStrips names the keys of a thinking parameter that carry no meaning
// once it has been reduced to a switch (Anthropic's budget_tokens, display):
// the client set them and they will not reach the model. Sorted — map order
// is random and the audit must be stable.
func ThinkingStrips(raw json.RawMessage) []string {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	out := make([]string, 0, len(obj))
	for k := range obj {
		if k != "type" {
			out = append(out, "thinking."+k)
		}
	}
	sort.Strings(out)
	return out
}
