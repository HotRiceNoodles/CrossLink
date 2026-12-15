package service

import (
	"encoding/json"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/router"
)

// applyThinkingDialect is the execution half of a mapping's thinking_dialect:
// the wire form in which its upstream reads the thinking on/off switch ("" =
// none, or nowhere to render it). It runs on the candidate's clone, after the
// dialect-param gate.
//
// The dialect is stamped on the envelope, so the adapter checkpoint renders
// whatever switch is on it in that form. The switch itself is the first of
// these the request offers, most authoritative first:
//
//   - an admin request_overrides.enable_thinking (already on the envelope);
//   - the client's reasoning_effort — low and none are off, the rest are on.
//     It is the unified control, so it outranks the older spellings;
//   - the client's enable_thinking (the gate let it through because the route
//     declares the dialect);
//   - the client's own chat_template_kwargs, when it names the target kwarg
//     of a same-protocol carry: it already speaks the upstream's form;
//   - the client's thinking parameter, when it is a switch.
//
// Nothing offered means nothing injected: the upstream's default stands.
//
// The thinking parameter stays on the internal request; the adapter
// checkpoint takes it off the wire when the switch replaces it and records
// what that dropped (budget_tokens, display).
func applyThinkingDialect(req *domain.OpenAIRequest, route *router.RouteResult, dialect string) {
	if dialect == "" {
		return
	}
	ext := ensureEnvelope(req)
	ext.ThinkingDialect = dialect

	if _, admin := route.RequestOverrides["enable_thinking"]; admin {
		return // the admin's value is on the envelope and outranks everything below
	}
	if on, sent := admission.EffortSwitch(clientEffort(req)); sent {
		// On a reasoning_effort route the wire already carries the client's
		// own value, which says more than on/off.
		if dialect != admission.ThinkingEffortDialect {
			setDialectParam(req, admission.EnvelopeEnableThinking, on)
		}
		return
	}
	if _, kept := ext.Params[admission.EnvelopeEnableThinking]; kept {
		return
	}
	if clientNamedSwitchTarget(ext, dialect) {
		return
	}
	if on, isSwitch := admission.ThinkingSwitch(req.Thinking); isSwitch {
		setDialectParam(req, admission.EnvelopeEnableThinking, on)
	}
}

// clientEffort is the effort the client asked for: reasoning_effort on the
// internal request (the openai field, a Responses reasoning.effort, or an
// anthropic-inbound output_config.effort before it was lifted), else the one
// still riding the envelope as output_config.
func clientEffort(req *domain.OpenAIRequest) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	if ext := req.Extensions; ext != nil {
		var oc struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(ext.Params["anthropic.output_config"], &oc) == nil {
			return oc.Effort
		}
	}
	return ""
}

// routeThinkingDialect is the thinking dialect a route can render: the one its
// mapping declared, on an adapter whose serialization renders it.
func routeThinkingDialect(r *router.RouteResult) string {
	if r.ThinkingDialect == "" || !routeSpeaksOpenAIWire(r) {
		return ""
	}
	return r.ThinkingDialect
}

// routeSpeaksOpenAIWire reports whether the candidate serializes through the
// envelope-aware OpenAI chat marshaler — the only place a thinking dialect or
// a forwarded top_k can be rendered.
func routeSpeaksOpenAIWire(r *router.RouteResult) bool {
	return r.ProviderRow != nil && outputConfigTranslatingAdapters[r.ProviderRow.AdapterType]
}

// clientNamedSwitchTarget reports whether the client's carried
// chat_template_kwargs already names the kwarg a nested dialect targets. Only
// a same-protocol carry reaches an OpenAI wire, so that is the only case
// counted: a cross-protocol one is stripped at the bridge whatever it names.
func clientNamedSwitchTarget(ext *domain.ProtocolExtensions, dialect string) bool {
	parent, name, nested := admission.ThinkingSwitchTarget(dialect)
	if !nested || ext.SourceProtocol != "openai" {
		return false
	}
	var kwargs map[string]json.RawMessage
	if json.Unmarshal(ext.RawParams[parent], &kwargs) != nil {
		return false
	}
	_, named := kwargs[name]
	return named
}

// applyTopKCarry is the execution half of a mapping's forward_top_k: an
// Anthropic-inbound top_k — it rides InboundSamplingMeta, the OpenAI-shaped
// request having no field for it — is put on the envelope for the adapter
// checkpoint to place on the wire. Without the switch the checkpoint drops it
// and records the strip, as before.
func applyTopKCarry(req *domain.OpenAIRequest, route *router.RouteResult) {
	if !route.ForwardTopK || !routeSpeaksOpenAIWire(route) ||
		req.InboundSamplingMeta == nil || req.InboundSamplingMeta.TopK == nil {
		return
	}
	setDialectParam(req, admission.EnvelopeTopK, *req.InboundSamplingMeta.TopK)
}
