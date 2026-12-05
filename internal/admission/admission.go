// Package admission holds the M3 request-admission core: classification of
// raw inbound protocol parameters per the M3.2 priority table (revision-4
// F-1 tiering). It lives outside handler/ so the pre-cache middleware
// (middleware/admission.go, design §2) can run it WITHOUT importing the
// handler package — handlers re-use the same result from the request context.
//
// See docs/design/protocol-envelope-and-admission.md and
// docs/plans/2026-11-21-provider-model-registration-improvement.md (M3.1–M3.4).
package admission

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/crosslink/internal/domain"
)

// AdmissionError is a stable, client-facing rejection. Param names the field
// (or the beta token); Reason is a machine-readable category.
type AdmissionError struct {
	Param  string
	Reason string
	// Detail carries the offending value for Reason=invalid_value, or the two
	// differing efforts ("<lifted> vs reasoning_effort=<native>") for conflict.
	Detail string
}

func (e *AdmissionError) Error() string {
	switch e.Reason {
	case "beta_token_not_allowed":
		return fmt.Sprintf("beta token %q is not enabled on this gateway; remove the anthropic-beta header or contact the operator", e.Param)
	case "invalid_value":
		return fmt.Sprintf("invalid value %q for parameter %q: not an admitted value on this gateway; remove it or use an admitted value", e.Detail, e.Param)
	case "conflict":
		return fmt.Sprintf("parameter %q conflicts with \"reasoning_effort\": both are present with different values (%s); send only one or make them equal", e.Param, e.Detail)
	default:
		return fmt.Sprintf("unsupported parameter %q: not enabled on this gateway; remove it from the request", e.Param)
	}
}

// billingCoupledParams lists params rejected outright in the first period
// (plan M2 item 4): each carries unverified pricing, server-side state, or
// unverified semantics. Registered rule tables (design §3) replace these sets
// as fields are verified.
var billingCoupledParams = map[string]map[string]bool{
	"anthropic": {
		"speed":         true, // fast mode: independent pricing + usage.speed settlement
		"service_tier":  true, // priority capacity billing
		"container":     true, // server-side container state
		"inference_geo": true, // data-residency coupling
		"diagnostics":   true, // prior-request server state
		"cache_control": true, // request-level cache billing
		"mcp_servers":   true, // server-side MCP connector: upstream-side tool execution + state
		// output_config moved to extensionParamRules (Phase-1 effort admission,
		// 2026-11-25 checklist): effort only, format/task_budget still rejected
		// by the shape validator below.
	},
	"openai": {
		"web_search_options": true, // introduces tool execution + billing
		"prediction":         true, // carries content
		"audio":              true, // multimodal execution
		"modalities":         true, // multimodal execution
	},
}

// knownTopLevelParams mirrors the request structs — everything the struct gate
// already parses. Unknown-but-scalar keys outside these sets observe-drop.
var knownTopLevelParams = map[string]map[string]bool{
	"anthropic": {
		"model": true, "max_tokens": true, "messages": true, "system": true,
		"stream": true, "temperature": true, "top_p": true, "top_k": true,
		"stop_sequences": true, "metadata": true, "tools": true,
		"tool_choice": true, "thinking": true,
	},
	"openai": {
		"model": true, "messages": true, "max_tokens": true,
		"max_completion_tokens": true, "n": true, "stream": true,
		"temperature": true, "top_p": true, "stop": true, "user": true,
		"stream_options": true, "tools": true, "tool_choice": true,
		"reasoning_effort": true, "thinking": true,
		// Wire-native generation params (struct fields — openai→openai
		// passthrough). service_tier stays OFF this list on purpose:
		// priority processing is billing-coupled.
		"response_format": true, "frequency_penalty": true,
		"presence_penalty": true, "seed": true,
		"parallel_tool_calls": true, "logprobs": true,
		"top_logprobs": true, "logit_bias": true, "store": true,
	},
}

// allowedBetaTokens is the code-level whitelist for billing/state-coupled
// tokens (M2 dual track). Entries land here only together with their
// verification record (Phase-2 checklist §4: 头与请求字段成套生效，并验证
// SSE、响应块及下一轮回传); purely-semantic tokens move to the
// settings-configured track later — also not before verification.
var allowedBetaTokens = map[string]bool{
	// Thinking progress display (2026-08-18): between-tool-call progress
	// arrives as thinking blocks — the 类二 fidelity chain (e8678e2) already
	// round-trips thinking blocks + signatures in both stream and non-stream,
	// so the token is verified end-to-end.
	"thinking-display-updates-2026-08-18": true,
	// Server-side compaction (2026-01-12): compaction blocks now survive the
	// full gateway round trip in all three lanes (Phase-2 三件套): request-side
	// replay (UnknownBlocks), non-stream response (ContentBlock.Raw +
	// AnthropicExtraBlocks) and stream events (PassthroughEvent verbatim,
	// index-synced), with usage.iterations carried for per-iteration
	// settlement. Deployed-upstream smoke still applies before relying on it.
	"compact-2026-01-12": true,
}

// AllowedBetaTokens returns the sorted code-level beta whitelist — the
// read-only admin view of what the running gateway admits (Phase-2 frontend
// capability card). The map above stays the source of truth.
func AllowedBetaTokens() []string {
	out := make([]string, 0, len(allowedBetaTokens))
	for tok := range allowedBetaTokens {
		out = append(out, tok)
	}
	sort.Strings(out)
	return out
}

// extensionParamRule registers an ADMISSIBLE dialect parameter (M3.2 first
// batch). A registered param is typed-validated and CARRIED on the envelope
// (Params) instead of observe-dropped; whether it is actually FORWARDED to a
// given upstream is decided at execution time by the route's
// allowed_extensions / request_overrides opt-in — cost-bearing dialect params
// must not reach an upstream without that model's consent.
type extensionParamRule struct {
	// EnvelopeKey is the namespaced Params key the value rides under.
	EnvelopeKey string
	// ValueType is the required JSON shape: "bool" | "number" | "string".
	ValueType string
}

var extensionParamRules = map[string]map[string]extensionParamRule{
	"openai": {
		// Qwen3 thinking switch: scalar bool, affects OUTPUT TOKEN VOLUME
		// (thinking is billed as output) — forwarded only on opted-in routes.
		"enable_thinking": {EnvelopeKey: "dialect.enable_thinking", ValueType: "bool"},
		// OpenAI's cache-routing hint (plan-pool KV-cache affinity,
		// docs/design/coding-token-plan-pool.md §7.1). Captured for the
		// gateway's own account affinity on EVERY route — the value only
		// reaches an upstream whose mapping opts in (strict OpenAI-compatible
		// vendors 400 on unknown params).
		"prompt_cache_key": {EnvelopeKey: "dialect.prompt_cache_key", ValueType: "string"},
	},
	"anthropic": {
		// Phase-1 effort admission (2026-11-25 checklist §2.1/§6): the object
		// rides the envelope and is forwarded ONLY on routes that opt in via
		// allowed_extensions AND whose api_version supports it (candidate-level
		// eligibility in service.FilterEffortEligibleRoutes). Shape validator
		// admits the effort subfield only; format/task_budget stay rejected.
		"output_config": {EnvelopeKey: "anthropic.output_config", ValueType: "output_config"},
	},
}

// allowedEfforts is the official output_config.effort enum. The gateway never
// injects a default — only explicitly sent values ride the envelope.
var allowedEfforts = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

func isJSONNull(v json.RawMessage) bool {
	return string(bytes.TrimSpace(v)) == "null"
}

// ExtensionParam returns the string value carried under envelopeKey, if the
// envelope holds a non-empty string there. Handlers use it to read an admitted
// dialect param for gateway-side behavior (e.g. the plan-pool affinity key)
// BEFORE per-candidate gating strips it off the clones.
func ExtensionParam(ext *domain.ProtocolExtensions, envelopeKey string) (string, bool) {
	if ext == nil {
		return "", false
	}
	raw, ok := ext.Params[envelopeKey]
	if !ok || len(raw) == 0 {
		return "", false
	}
	var s string
	if isJSONNull(raw) || json.Unmarshal(raw, &s) != nil || s == "" {
		return "", false
	}
	return s, true
}

// EnvelopeReasoningEffort is the Params key under which an admitted
// reasoning.effort rides after admission — the value LiftReasoningEffort
// copies into the native reasoning_effort field. It has no wire name: it never
// serializes on its own.
const EnvelopeReasoningEffort = "openai.reasoning_effort"

// LiftReasoningEffort copies an admitted reasoning.effort into the request's
// native reasoning_effort field when the client sent no reasoning_effort. From
// here on the request IS a reasoning_effort request for every consumer —
// openai-wire serialization, the anthropic reverse mapping, budget, cache and
// idempotency alike. A nil envelope or a client-sent reasoning_effort leaves
// the request untouched.
func LiftReasoningEffort(req *domain.OpenAIRequest, ext *domain.ProtocolExtensions) {
	if req == nil || req.ReasoningEffort != "" {
		return
	}
	if effort, ok := ExtensionParam(ext, EnvelopeReasoningEffort); ok {
		req.ReasoningEffort = effort
	}
}

// DialectWireName maps an envelope Params key back to its upstream wire name
// for the serialization-side merge; ok=false for keys without a wire form.
func DialectWireName(envelopeKey string) (string, bool) {
	for _, rules := range extensionParamRules {
		for wire, r := range rules {
			if r.EnvelopeKey == envelopeKey {
				return wire, true
			}
		}
	}
	return "", false
}

// Admit classifies the raw body + beta header per the priority table and
// returns the envelope to attach to the request. A nil envelope with a nil
// error means "nothing to carry" — callers treat that as pass-through.
func Admit(source string, rawBody []byte, betaHeader string) (*domain.ProtocolExtensions, error) {
	var top map[string]json.RawMessage
	if len(rawBody) > 0 && json.Unmarshal(rawBody, &top) != nil {
		// Not a JSON object at top level: the struct unmarshal downstream
		// owns reporting malformed bodies.
		return nil, nil
	}
	rejected := billingCoupledParams[source]
	known := knownTopLevelParams[source]
	extRules := extensionParamRules[source]
	var env *domain.ProtocolExtensions
	for k, v := range top {
		if rejected[k] {
			return nil, &AdmissionError{Param: k, Reason: "unsupported_parameter"}
		}
		if known[k] {
			// Reverse mapping (2026-11-26, checklist 已知问题 #1): openai-native
			// effort/format ALSO envelope-ize as anthropic.output_config, so the
			// anthropic-upstream translation (mergeOutputConfig) and the whole
			// governance chain inherit automatically. Openai wire behavior is
			// unchanged — the struct field keeps serializing natively; the
			// envelope copy only rides the cross-protocol lane. Only shared-enum
			// effort values map (openai "minimal" has no anthropic pair).
			if source == "openai" {
				switch k {
				case "reasoning_effort":
					var s string
					if json.Unmarshal(v, &s) == nil && allowedEfforts[s] {
						env = carryOutputConfigField(env, source, "effort", v)
					}
				case "response_format":
					var probe map[string]json.RawMessage
					if json.Unmarshal(v, &probe) == nil && len(probe) > 0 {
						env = carryOutputConfigField(env, source, "format", v)
					}
				}
			}
			continue
		}
		if rule, ok := extRules[k]; ok {
			// Registered dialect param: typed-validated and carried on the
			// envelope — forwarding is gated per-route at execution.
			if err := checkExtensionShape(k, v, rule.ValueType); err != nil {
				return nil, err
			}
			if env == nil {
				env = &domain.ProtocolExtensions{SourceProtocol: source}
			}
			if env.Params == nil {
				env.Params = make(map[string]json.RawMessage)
			}
			env.Params[rule.EnvelopeKey] = v
			continue
		}
		// Responses-style reasoning object on the chat-completions surface.
		// A null or scalar `reasoning` carries nothing: observe-dropped below
		// like any unknown scalar.
		if source == "openai" && k == "reasoning" && isStructuredJSON(v) {
			carried, aerr := admitReasoningObject(env, top, v)
			if aerr != nil {
				return nil, aerr
			}
			env = carried
			continue
		}
		if isStructuredJSON(v) {
			return nil, &AdmissionError{Param: k, Reason: "unsupported_parameter"}
		}
		// Unknown scalar: observe-drop (identical outcome to the struct gate;
		// logged so operators see what clients are sending).
		slog.Info("admission: observe-dropped unknown scalar param",
			"protocol", source, "param", k)
	}

	if source == "anthropic" && strings.TrimSpace(betaHeader) != "" {
		tokens := ParseBetaTokens(betaHeader)
		for _, tok := range tokens {
			if !allowedBetaTokens[tok] {
				return nil, &AdmissionError{Param: tok, Reason: "beta_token_not_allowed"}
			}
		}
		// All tokens whitelisted (not reachable while the whitelist is empty,
		// but the plumbing is the deliverable): record the deduped header.
		if env == nil {
			env = &domain.ProtocolExtensions{SourceProtocol: source}
		}
		env.Headers = map[string]string{"anthropic-beta": strings.Join(tokens, ",")}
	}
	return env, nil
}

// checkExtensionShape validates a registered dialect param's JSON shape
// before it rides the envelope.
func checkExtensionShape(param string, v json.RawMessage, want string) error {
	switch want {
	case "bool":
		var b bool
		if json.Unmarshal(v, &b) == nil {
			return nil
		}
	case "number":
		var f float64
		if json.Unmarshal(v, &f) == nil {
			return nil
		}
	case "string":
		var s string
		// json.Unmarshal reads a JSON null into a string as "" without an
		// error; carried verbatim it would be forwarded upstream as null.
		if !isJSONNull(v) && json.Unmarshal(v, &s) == nil {
			return nil
		}
	case "output_config":
		return validateOutputConfig(param, v)
	}
	return &AdmissionError{Param: param, Reason: "unsupported_parameter"}
}

// validateOutputConfig enforces the carry surface: effort (official enum,
// Phase-1) and format (structured outputs, Phase-2 — object shape only, the
// upstream owns schema validation; its wire shape is Anthropic's flat
// {"type":"json_schema","schema"}, which the outbound adapters rewrite for
// the upstream's own protocol — see OutputConfigForAnthropic / FormatForOpenAI).
// task_budget stays rejected until its own verification round (server-side
// pacing state). Unknown subfields are named in the rejection so the client
// knows exactly what to remove.
func validateOutputConfig(param string, v json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(v, &fields); err != nil || len(fields) == 0 {
		return &AdmissionError{Param: param, Reason: "unsupported_parameter"}
	}
	for k, raw := range fields {
		switch k {
		case "effort":
			var effort string
			if err := json.Unmarshal(raw, &effort); err != nil || !allowedEfforts[effort] {
				return &AdmissionError{Param: param + ".effort", Reason: "invalid_value", Detail: effort}
			}
		case "format":
			var probe map[string]json.RawMessage
			if err := json.Unmarshal(raw, &probe); err != nil || len(probe) == 0 {
				return &AdmissionError{Param: param + ".format", Reason: "invalid_value", Detail: "object required"}
			}
		default:
			return &AdmissionError{Param: param + "." + k, Reason: "unsupported_parameter"}
		}
	}
	return nil
}

// admitReasoningObject admits the Responses-style `reasoning` object on the
// openai chat-completions surface. Clients increasingly send it there although
// chat completions spells the same control `reasoning_effort`; the two efforts
// are one parameter, so reasoning.effort is treated EXACTLY as
// reasoning_effort:
//   - envelope-ized into anthropic.output_config for anthropic upstreams (same
//     rule as the native param: shared-enum values only), and
//   - published under EnvelopeReasoningEffort for the handler to lift into the
//     native field (LiftReasoningEffort).
//
// Conflict rule (OpenRouter-compatible): both sent and equal → pass; both sent
// and different → reject. Any other subfield (summary, max_tokens, exclude,
// enabled…) has no chat-completions equivalent and changes thinking volume or
// spend, so it is rejected BY NAME rather than dropped.
func admitReasoningObject(env *domain.ProtocolExtensions, top map[string]json.RawMessage, v json.RawMessage) (*domain.ProtocolExtensions, *AdmissionError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(v, &fields); err != nil || fields == nil {
		return nil, &AdmissionError{Param: "reasoning", Reason: "unsupported_parameter"}
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	// Sorted so a body with several unadmitted subfields always names the
	// same one (map iteration order is random).
	sort.Strings(keys)
	for _, k := range keys {
		if k != "effort" {
			return nil, &AdmissionError{Param: "reasoning." + k, Reason: "unsupported_parameter"}
		}
	}
	raw, ok := fields["effort"]
	if !ok || isJSONNull(raw) {
		return env, nil
	}
	var effort string
	if err := json.Unmarshal(raw, &effort); err != nil {
		return nil, &AdmissionError{Param: "reasoning.effort", Reason: "invalid_value", Detail: string(raw)}
	}
	if effort == "" {
		return env, nil
	}
	if native, ok := top["reasoning_effort"]; ok {
		var s string
		if !isJSONNull(native) && json.Unmarshal(native, &s) == nil && s != "" && s != effort {
			return nil, &AdmissionError{
				Param:  "reasoning.effort",
				Reason: "conflict",
				Detail: fmt.Sprintf("%s vs reasoning_effort=%s", effort, s),
			}
		}
	}
	if env == nil {
		env = &domain.ProtocolExtensions{SourceProtocol: "openai"}
	}
	if env.Params == nil {
		env.Params = make(map[string]json.RawMessage)
	}
	env.Params[EnvelopeReasoningEffort] = raw
	if allowedEfforts[effort] {
		env = carryOutputConfigField(env, "openai", "effort", raw)
	}
	slog.Info("admission: reasoning.effort treated as reasoning_effort", "protocol", "openai", "effort", effort)
	return env, nil
}

// OutputConfigForAnthropic rewrites an envelope-carried output_config object
// into Anthropic's wire shape for a native anthropic upstream. The envelope
// keeps format in the SOURCE protocol's shape, and the two differ:
//
//	openai    response_format        {"type":"json_schema","json_schema":{"name","strict","schema"}}
//	anthropic output_config.format   {"type":"json_schema","schema"}
//
// so an openai-inbound schema is flattened (name / strict have no Anthropic
// field), and a format Anthropic cannot express (json_object, text) is dropped
// — the rule for every untranslatable param — instead of being forwarded to a
// certain 400. Objects from anthropic-inbound requests come back unchanged.
// The result is empty when nothing is left to forward.
func OutputConfigForAnthropic(sourceProtocol string, raw json.RawMessage) json.RawMessage {
	if sourceProtocol != "openai" || len(raw) == 0 {
		return raw
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return raw
	}
	format, hasFormat := fields["format"]
	if !hasFormat {
		return raw
	}
	flat := flatJSONSchemaFormat(format)
	if len(flat) == 0 {
		delete(fields, "format")
	} else {
		fields["format"] = flat
	}
	if len(fields) == 0 {
		return nil
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// flatJSONSchemaFormat reduces either protocol's json_schema format to
// Anthropic's flat {"type":"json_schema","schema"}; nil when it is not a
// json_schema format or carries no schema.
func flatJSONSchemaFormat(format json.RawMessage) json.RawMessage {
	var f map[string]json.RawMessage
	if json.Unmarshal(format, &f) != nil {
		return nil
	}
	var typ string
	if raw, ok := f["type"]; ok {
		_ = json.Unmarshal(raw, &typ)
	}
	if typ != "json_schema" {
		return nil
	}
	schema, hasSchema := f["schema"]
	if !hasSchema {
		var nested map[string]json.RawMessage
		if raw, ok := f["json_schema"]; ok && json.Unmarshal(raw, &nested) == nil {
			schema = nested["schema"]
		}
	}
	if len(schema) == 0 {
		return nil
	}
	out, err := json.Marshal(map[string]json.RawMessage{"type": json.RawMessage(`"json_schema"`), "schema": schema})
	if err != nil {
		return nil
	}
	return out
}

// FormatForOpenAI is the mirror for an openai-protocol upstream: an
// anthropic-inbound flat format becomes openai's nested json_schema (openai
// requires a name; "response" stands in when the client sent none). Any other
// shape — an openai-inbound format, or a type openai already owns — comes
// back unchanged.
func FormatForOpenAI(sourceProtocol string, format json.RawMessage) json.RawMessage {
	if sourceProtocol != "anthropic" || len(format) == 0 {
		return format
	}
	var f map[string]json.RawMessage
	if json.Unmarshal(format, &f) != nil {
		return format
	}
	if _, nested := f["json_schema"]; nested {
		return format
	}
	var typ string
	if raw, ok := f["type"]; ok {
		_ = json.Unmarshal(raw, &typ)
	}
	// Anthropic's format type defaults to json_schema when omitted.
	if typ != "" && typ != "json_schema" {
		return format
	}
	schema, hasSchema := f["schema"]
	if !hasSchema || len(schema) == 0 {
		return format
	}
	inner := map[string]json.RawMessage{"name": json.RawMessage(`"response"`), "schema": schema}
	if name, ok := f["name"]; ok && len(name) > 0 {
		inner["name"] = name
	}
	if strict, ok := f["strict"]; ok {
		inner["strict"] = strict
	}
	innerJSON, err := json.Marshal(inner)
	if err != nil {
		return format
	}
	out, err := json.Marshal(map[string]json.RawMessage{"type": json.RawMessage(`"json_schema"`), "json_schema": innerJSON})
	if err != nil {
		return format
	}
	return out
}

// carryOutputConfigField merges one field into the envelope's
// anthropic.output_config object (reverse mapping: openai-native params ride
// the same carry the anthropic-side admission produces).
func carryOutputConfigField(env *domain.ProtocolExtensions, source, field string, raw json.RawMessage) *domain.ProtocolExtensions {
	if env == nil {
		env = &domain.ProtocolExtensions{SourceProtocol: source}
	}
	if env.Params == nil {
		env.Params = make(map[string]json.RawMessage)
	}
	var fields map[string]json.RawMessage
	if oc := env.Params["anthropic.output_config"]; len(oc) > 0 {
		_ = json.Unmarshal(oc, &fields)
	}
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	fields[field] = raw
	if merged, err := json.Marshal(fields); err == nil {
		env.Params["anthropic.output_config"] = merged
	}
	return env
}

// ParseBetaTokens splits and dedupes an anthropic-beta header value.
func ParseBetaTokens(header string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, tok := range strings.Split(header, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

// isStructuredJSON reports whether the raw value is an object or array — the
// shape tier that can introduce execution/billing semantics (F-1 tiering).
func isStructuredJSON(v json.RawMessage) bool {
	for _, b := range v {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}
