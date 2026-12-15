package provider

import (
	"context"
	"encoding/json"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
)

// The thinking switch on an OpenAI wire. A mapping's thinking_dialect says
// where its upstream reads the switch (service.ApplyThinkingDialect stamps it
// on the envelope and derives dialect.enable_thinking from the client's
// thinking parameter); this is where that reaches the wire. The switch itself
// is rendered with the other dialect params in marshalChatBodyWithExtensions.

// thinkingSwitchReplaced reports whether this outbound body replaces the
// client's thinking parameter with the route's switch: the envelope carries a
// dialect, and the parameter is a switch the gateway recognizes. Anything
// else — no dialect, no parameter, or a shape the gateway does not know —
// travels as it came.
func thinkingSwitchReplaced(ext *domain.ProtocolExtensions, req *domain.OpenAIRequest) bool {
	if ext == nil || ext.ThinkingDialect == "" {
		return false
	}
	_, ok := admission.ThinkingSwitch(req.Thinking)
	return ok
}

// thinkingEffortOnWire is the reasoning_effort a reasoning_effort dialect
// carries the switch in, when the envelope holds one. It is rendered after
// the other params on purpose: it is the word on reasoning_effort, over an
// anthropic-inbound output_config effort that would otherwise land there.
func thinkingEffortOnWire(ext *domain.ProtocolExtensions) (json.RawMessage, bool) {
	if ext.ThinkingDialect != admission.ThinkingEffortDialect {
		return nil, false
	}
	raw, ok := ext.Params[admission.EnvelopeEnableThinking]
	if !ok {
		return nil, false
	}
	var on bool
	if json.Unmarshal(raw, &on) != nil {
		return nil, false
	}
	return json.RawMessage(`"` + admission.ThinkingEffort(on) + `"`), true
}

// replaceThinkingSwitch takes the client's thinking parameter off the wire
// and records what that dropped — the keys that carry no meaning once it is a
// switch (budget_tokens, display) — on the attempt's strip sink.
func replaceThinkingSwitch(ctx context.Context, req *domain.OpenAIRequest, providerName string, top map[string]json.RawMessage) {
	delete(top, "thinking")
	for _, name := range admission.ThinkingStrips(req.Thinking) {
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider: providerName,
			Param:    name,
			Reason:   crossProtocolStripReason,
		})
	}
}
