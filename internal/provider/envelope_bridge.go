package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/unknownparams"
)

// Outbound half of the open inbound list (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md).
//
// The inbound gateway carries every unmodeled top-level field verbatim on the
// envelope (ProtocolExtensions.RawParams) instead of deciding on the client's
// behalf. What reaches an upstream is bridged HERE, per candidate:
//
//   - same protocol as the inbound: forwarded as-is, the upstream being the
//     authority on what it accepts;
//   - across protocols: stripped, with one audit record per param on the
//     attempt's strip sink (usage-log attempts timeline).
//
// Registered params (envelope Params) are NOT handled here — each keeps its
// own validated carry and forwarding rule.

// crossProtocolStripCap bounds the audit records written for one attempt so a
// request carrying hundreds of unmodeled fields cannot inflate the usage row.
const crossProtocolStripCap = 20

const crossProtocolStripReason = "cross_protocol_no_equivalent"

// CrossProtocolStripReason is the audit reason for a param the upstream's wire
// has no form for — the same record on every endpoint, so a reader of the
// attempts timeline needs one vocabulary.
const CrossProtocolStripReason = crossProtocolStripReason

// bridgeCarry is the outbound checkpoint of the raw carry. It reports what
// happens to every carried field and beta token for the unknown-param census
// (unknownparams): forwarded when the upstream speaks the inbound's protocol,
// stripped otherwise. On that cross-protocol hop it also writes one audit
// record per name onto the attempt's strip sink. Call it once per outbound
// body, before anything else looks at the carry — the audit is not idempotent.
func bridgeCarry(ctx context.Context, ext *domain.ProtocolExtensions, wire, providerName, model string) {
	if ext == nil {
		return
	}
	unknownparams.NoteOutcomes(ctx, ext, ext.SourceProtocol == wire, providerName, model)
	if ext.SourceProtocol == wire {
		return
	}
	auditCarryStrips(ctx, ext, providerName, crossProtocolStripReason)
}

// auditUntranslatableKnown records the request params that the inbound
// protocol models, the client set on purpose, and the upstream's wire has no
// form for. They are not unknown to the gateway, so the census does not count
// them; but the cross-protocol translation drops them without a word, and
// the client has no way to tell that its penalties or its top_k never reached
// the model. One record per param, on the attempt's strip sink.
//
// The internal request is OpenAI-shaped, so each group is recognized by what
// can only have come from that protocol's client:
//   - dropsOpenAINative: the wire has no form for the OpenAI-native generation
//     params. The Anthropic translation never sets them, so their presence
//     means an openai-inbound client.
//   - dropsTopK: the wire has no form for top_k, which rides InboundSamplingMeta
//     and is set only by the Anthropic translation — unless the route forwards
//     it (topKForwarded).
func auditUntranslatableKnown(ctx context.Context, req *domain.OpenAIRequest, providerName string, dropsOpenAINative, dropsTopK bool) {
	if req == nil {
		return
	}
	var names []string
	if dropsOpenAINative {
		// Values equal to the protocol default change nothing when dropped.
		if req.N != nil && *req.N != 1 {
			names = append(names, "n")
		}
		if req.FrequencyPenalty != nil {
			names = append(names, "frequency_penalty")
		}
		if req.PresencePenalty != nil {
			names = append(names, "presence_penalty")
		}
		if req.Seed != nil {
			names = append(names, "seed")
		}
		if (req.Logprobs != nil && *req.Logprobs) || req.TopLogprobs != nil {
			names = append(names, "logprobs")
		}
		if req.TopLogprobs != nil {
			names = append(names, "top_logprobs")
		}
		if nonEmptyJSONObject(req.LogitBias) {
			names = append(names, "logit_bias")
		}
		if req.Store != nil && *req.Store {
			names = append(names, "store")
		}
		if req.ParallelToolCalls != nil && !*req.ParallelToolCalls && req.ToolChoice == nil {
			// Only ever mapped as a companion of tool_choice.
			names = append(names, "parallel_tool_calls")
		}
		// effort and format reach an Anthropic wire only through the envelope's
		// output_config; a value without an Anthropic pair (effort "minimal",
		// a json_object / text format) is not carried.
		carried := carriedOutputConfig(req.Extensions)
		if req.ReasoningEffort != "" && !carried["effort"] {
			names = append(names, "reasoning_effort")
		}
		if len(req.ResponseFormat) > 0 && !carried["format"] {
			names = append(names, "response_format")
		}
	}
	if dropsTopK && req.InboundSamplingMeta != nil && req.InboundSamplingMeta.TopK != nil && !topKForwarded(req.Extensions) {
		names = append(names, "top_k")
	}
	for _, name := range names {
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider: providerName,
			Param:    name,
			Reason:   crossProtocolStripReason,
		})
	}
}

// carriedOutputConfig reports which subfields of output_config will reach an
// Anthropic wire for this request: the modeled ones on the envelope, reduced
// to what the Anthropic wire can express.
func carriedOutputConfig(ext *domain.ProtocolExtensions) map[string]bool {
	out := map[string]bool{}
	if ext == nil {
		return out
	}
	raw := admission.OutputConfigForAnthropic(ext.SourceProtocol, ext.Params["anthropic.output_config"])
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return out
	}
	for k, v := range fields {
		if len(v) > 0 {
			out[k] = true
		}
	}
	return out
}

func nonEmptyJSONObject(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	return json.Unmarshal(raw, &fields) == nil && len(fields) > 0
}

// topKForwarded reports whether the route forwards this request's top_k to the
// OpenAI wire (a mapping's forward_top_k): it rides the envelope then, is
// placed on the wire by marshalChatBodyWithExtensions, and is no strip.
func topKForwarded(ext *domain.ProtocolExtensions) bool {
	if ext == nil {
		return false
	}
	_, ok := ext.Params[admission.EnvelopeTopK]
	return ok
}

// auditCarryStrips writes one strip record per carried field (capped, sorted)
// and one for the beta header onto the attempt's strip sink. reason says why
// the carry was dropped.
func auditCarryStrips(ctx context.Context, ext *domain.ProtocolExtensions, providerName, reason string) {
	names := make([]string, 0, len(ext.RawParams))
	for k := range ext.RawParams {
		names = append(names, k)
	}
	sort.Strings(names) // map order is random; the audit must be stable
	for i, name := range names {
		if i == crossProtocolStripCap {
			upstream.RecordParamStrip(ctx, upstream.ParamStrip{
				Provider: providerName,
				Param:    fmt.Sprintf("(%d more)", len(names)-i),
				Reason:   reason,
			})
			break
		}
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider: providerName,
			Param:    name,
			Reason:   reason,
		})
	}
	if v := ext.Headers["anthropic-beta"]; v != "" {
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider: providerName,
			Param:    "anthropic-beta",
			Reason:   reason,
		})
	}
}

// bridgeRawParams merges the raw carry into an outbound body when the
// upstream speaks the inbound's protocol, never overriding a key the
// serializer already produced. A nested subfield (admission.NestedParams)
// goes back inside its parent object instead of to the top level. A carried
// object beside an object the serializer already produced — the thinking
// switch rendered into chat_template_kwargs — keeps its other subfields; one
// already on the wire wins. A cross-protocol carry is never merged:
// bridgeCarry audited it. The return reports whether the body changed.
func bridgeRawParams(ext *domain.ProtocolExtensions, wire string, top map[string]json.RawMessage) (changed bool) {
	if ext == nil || ext.SourceProtocol != wire {
		return false
	}
	for k, v := range ext.RawParams {
		if parent, sub, nested := strings.Cut(k, "."); nested && ext.NestedParams[k] {
			changed = mergeNestedParam(top, parent, sub, v) || changed
			continue
		}
		existing, exists := top[k]
		if exists {
			changed = mergeObjectSubfields(top, k, existing, v) || changed
			continue
		}
		top[k] = v
		changed = true
	}
	return changed
}

// mergeNestedParam lands an unmodeled subfield inside its parent object,
// creating the parent when nothing modeled put it there and never overriding
// a subfield already present (the modeled path's). A parent that is not an
// object is the serializer's own value and cannot take subfields. The return
// reports whether the body changed.
func mergeNestedParam(top map[string]json.RawMessage, parent, sub string, v json.RawMessage) bool {
	fields := map[string]json.RawMessage{}
	if existing, ok := top[parent]; ok {
		if json.Unmarshal(existing, &fields) != nil || fields == nil {
			return false
		}
	}
	if _, exists := fields[sub]; exists {
		return false
	}
	fields[sub] = v
	if out, err := json.Marshal(fields); err == nil {
		top[parent] = out
		return true
	}
	return false
}

// mergeObjectSubfields adds the subfields of a carried object (carried) that
// the same-named object already on the wire (onWire) lacks. A no-op — false —
// unless both are objects; a subfield already on the wire wins.
func mergeObjectSubfields(top map[string]json.RawMessage, key string, onWire, carried json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(onWire, &fields) != nil || fields == nil {
		return false
	}
	var extra map[string]json.RawMessage
	if json.Unmarshal(carried, &extra) != nil || extra == nil {
		return false
	}
	changed := false
	for sub, v := range extra {
		if _, present := fields[sub]; !present {
			fields[sub] = v
			changed = true
		}
	}
	if changed {
		if out, err := json.Marshal(fields); err == nil {
			top[key] = out
		}
	}
	return changed
}
