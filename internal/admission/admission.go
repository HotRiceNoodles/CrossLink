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
	"reflect"
	"sort"
	"strings"

	"github.com/crosslink/internal/domain"
)

// AdmissionError is a stable, client-facing rejection. Param names the field;
// Reason is a machine-readable category.
type AdmissionError struct {
	Param  string
	Reason string
	// Detail carries the offending value for Reason=invalid_value, the two
	// differing efforts ("<lifted> vs reasoning_effort=<native>") for conflict,
	// or the reason the param is on the deny list for Reason=not_allowed.
	Detail string
	// Raw is the refused value as the client sent it, for Reason=not_allowed:
	// the census records the name and its shape, never the value.
	Raw json.RawMessage
}

// Refused reports whether err is a deny-list rejection and, if so, the
// refused param's name and the value as sent.
func Refused(err error) (name string, raw json.RawMessage, ok bool) {
	if ae, is := err.(*AdmissionError); is && ae.Reason == "not_allowed" {
		return ae.Param, ae.Raw, true
	}
	return "", nil, false
}

func (e *AdmissionError) Error() string {
	switch e.Reason {
	case "invalid_value":
		return fmt.Sprintf("invalid value %q for parameter %q: not an admitted value on this gateway; remove it or use an admitted value", e.Detail, e.Param)
	case "not_allowed":
		return fmt.Sprintf("parameter %q is not allowed on this gateway: %s; remove it from the request", e.Param, e.Detail)
	case "conflict":
		return fmt.Sprintf("parameter %q conflicts with \"reasoning_effort\": both are present with different values (%s); send only one or make them equal", e.Param, e.Detail)
	default:
		return fmt.Sprintf("unsupported parameter %q: not enabled on this gateway; remove it from the request", e.Param)
	}
}

// knownTopLevelParams mirrors the request structs — everything the struct gate
// already parses. On both surfaces every other top-level key is carried
// verbatim (see Admit).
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
		// passthrough).
		"response_format": true, "frequency_penalty": true,
		"presence_penalty": true, "seed": true,
		"parallel_tool_calls": true, "logprobs": true,
		"top_logprobs": true, "logit_bias": true, "store": true,
	},
}

// deniedParams is the gateway's deny list, by inbound surface. Both surfaces
// are open lists — a field the upstream might know is forwarded for the
// upstream to judge — so an entry has to clear a different bar: it is a known
// server-side capability rather than a parameter, and letting it through
// means the upstream acts on the caller's behalf in a way the gateway can
// neither see nor bill. The list was emptied on 2026-12-09 and restarted the
// next day with these two (docs/plans/
// 2026-12-09-claude-code-gateway-adaptation.md §18). Add an entry only with
// that bar.
//
// What is deliberately NOT on it: Anthropic's server tools declared inside
// `tools` (web_search_20250305 and the like) travel in the tools array, which
// is re-emitted verbatim for same-protocol upstreams; closing that door means
// filtering tool types, a separate decision.
var deniedParams = map[string]map[string]string{
	"openai": {
		// Turns on the upstream's server-side web search: the queries are
		// generated upstream, so the gateway's guardrails never see them, and
		// the per-search fee is not a token fee.
		"web_search_options": "it turns on the upstream's server-side web search",
	},
	"anthropic": {
		// Makes the upstream connect to MCP servers named in the request.
		"mcp_servers": "it makes the upstream connect to servers named in the request",
	},
}

// DeniedParams lists the deny list by param name, sorted — the read-only
// capability view. Empty means every unmodeled field is forwarded.
func DeniedParams() []string {
	out := make([]string, 0, 4)
	for _, surface := range deniedParams {
		for name := range surface {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// extensionParamRule registers an ADMISSIBLE dialect parameter (M3.2 first
// batch). A registered param is typed-validated and CARRIED on the envelope
// (Params) with typed validation, apart from the raw carry of unmodeled
// fields; whether it is actually FORWARDED to a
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
		// output_config: effort and format are the modeled subfields of a
		// split carry (admitOutputConfig) — never rejected, forwarded by
		// default to an Anthropic-protocol upstream whatever its api_version,
		// translated on an OpenAI-protocol hop.
		"output_config": {EnvelopeKey: "anthropic.output_config", ValueType: "output_config"},
		// output_format is output_config's beta name: structured outputs were
		// asked for under it before the field was renamed. Unmodeled, it was an
		// unknown field — carried raw to a Messages upstream and dropped on any
		// other — so a client still on the name that asked for a JSON schema
		// was answered in prose. Same carry, same rules.
		"output_format": {EnvelopeKey: "anthropic.output_config", ValueType: "output_config"},
	},
}

// allowedEfforts is the official output_config.effort enum. It does not gate
// an anthropic-inbound effort — the upstream judges values — and the gateway
// never injects a default. It marks the openai-native reasoning_effort values
// that have an anthropic pair, and so envelope-ize for a cross-protocol hop.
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

// Admit classifies the raw body + beta header and returns the envelope to
// attach to the request. A nil envelope with a nil error means "nothing to
// carry" — callers treat that as pass-through.
//
// Both inbound surfaces are OPEN LISTS (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md): every unmodeled
// top-level field is carried verbatim and every anthropic-beta token is
// carried, with no rejection list. The inbound gateway does not decide on the
// upstream's behalf — clients such as Claude Code treat an ANTHROPIC_BASE_URL
// gateway as the Claude API and send the full capability set. What actually
// reaches an upstream is decided at the outbound checkpoint (same protocol:
// forwarded as-is; cross protocol: stripped with an audit record). What is
// still rejected: the deny list (deniedParams), the type check of two
// registered scalar params, and two client fields that disagree on effort.
func Admit(source string, rawBody []byte, betaHeader string) (*domain.ProtocolExtensions, error) {
	var top map[string]json.RawMessage
	if len(rawBody) > 0 && json.Unmarshal(rawBody, &top) != nil {
		// Not a JSON object at top level: the struct unmarshal downstream
		// owns reporting malformed bodies.
		return nil, nil
	}
	known := knownTopLevelParams[source]
	extRules := extensionParamRules[source]
	var env *domain.ProtocolExtensions
	for k, v := range top {
		if known[k] {
			// Reverse mapping (2026-11-26, checklist 已知问题 #1): openai-native
			// effort/format ALSO envelope-ize as anthropic.output_config, so the
			// anthropic-upstream translation (mergeEnvelope) and the whole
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
			if rule.ValueType == "output_config" {
				// Both names on one request: output_config is the client's word,
				// and the beta one rides as the unmodeled field it then is.
				if _, hasCurrent := top["output_config"]; hasCurrent && k == "output_format" {
					env = carryRawParam(env, source, k, v)
					continue
				}
				// An object: split into modeled subfields and the rest. Never
				// rejected — see admitOutputConfig.
				env = admitOutputConfig(env, k, rule.EnvelopeKey, v)
				continue
			}
			// Registered scalar dialect param: type-validated and carried on
			// the envelope — forwarding is gated per-route at execution.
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
		// Responses-style reasoning object on the chat-completions surface:
		// reasoning_effort by another name, plus whatever else it carries.
		if source == "openai" && k == "reasoning" {
			carried, aerr := admitReasoningObject(env, top, v)
			if aerr != nil {
				return nil, aerr
			}
			env = carried
			continue
		}
		if reason, denied := deniedParams[source][k]; denied {
			return nil, &AdmissionError{Param: k, Reason: "not_allowed", Detail: reason, Raw: v}
		}
		// Unmodeled field, any shape (scalar, object, array, null): carry it
		// verbatim; the outbound checkpoint forwards or strips it.
		env = carryRawParam(env, source, k, v)
	}

	if source == "anthropic" && strings.TrimSpace(betaHeader) != "" {
		// Open list: every token is carried, deduped. No whitelist — the set
		// changes with each client release and the upstream is the authority
		// on which betas it takes.
		tokens := ParseBetaTokens(betaHeader)
		if env == nil {
			env = &domain.ProtocolExtensions{SourceProtocol: source}
		}
		env.Headers = map[string]string{"anthropic-beta": strings.Join(tokens, ",")}
	}
	return env, nil
}

// SourceResponses is the inbound protocol of /v1/responses.
const SourceResponses = "responses"

// modeledFields lists a request struct's top-level JSON names, read off the
// struct itself so a hand-kept table cannot drift from it.
func modeledFields(v any) map[string]bool {
	out := map[string]bool{}
	t := reflect.TypeOf(v)
	for i := 0; i < t.NumField(); i++ {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if tag != "" && tag != "-" {
			out[tag] = true
		}
	}
	return out
}

// responsesModeledFields is what domain.ResponsesRequest parses. There is no
// admission gate on /v1/responses — the handler forwards the original body to
// a Responses-capable upstream as it is — so nothing is validated or rejected
// there; the list only says which top-level fields the struct gate would drop
// on a translation.
var responsesModeledFields = modeledFields(domain.ResponsesRequest{})

// AdmitResponses lists the top-level fields of a Responses request that the
// gateway does not model, for the unknown-param census. Never rejects; a body
// that is not a JSON object is the struct unmarshal's to report (nil result).
func AdmitResponses(rawBody []byte) *domain.ProtocolExtensions {
	var top map[string]json.RawMessage
	if len(rawBody) == 0 || json.Unmarshal(rawBody, &top) != nil {
		return nil
	}
	var env *domain.ProtocolExtensions
	for k, v := range top {
		if responsesModeledFields[k] {
			continue
		}
		env = carryRawParam(env, SourceResponses, k, v)
	}
	return env
}

// carryRawParam adds one unmodeled top-level field to the envelope's raw
// carry, keyed by its wire name.
func carryRawParam(env *domain.ProtocolExtensions, source, name string, raw json.RawMessage) *domain.ProtocolExtensions {
	if env == nil {
		env = &domain.ProtocolExtensions{SourceProtocol: source}
	}
	if env.RawParams == nil {
		env.RawParams = make(map[string]json.RawMessage)
	}
	env.RawParams[name] = raw
	return env
}

// carrySubParam adds one unmodeled subfield of a registered object param to
// the raw carry, under "<parent>.<subfield>", and marks it as nested so the
// outbound bridge puts it back inside its parent on a same-protocol hop.
func carrySubParam(env *domain.ProtocolExtensions, source, parent, sub string, raw json.RawMessage) *domain.ProtocolExtensions {
	env = carryRawParam(env, source, parent+"."+sub, raw)
	if env.NestedParams == nil {
		env.NestedParams = make(map[string]bool)
	}
	env.NestedParams[parent+"."+sub] = true
	return env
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
	}
	return &AdmissionError{Param: param, Reason: "unsupported_parameter"}
}

// admitOutputConfig splits an anthropic-inbound output_config object into the
// subfields the gateway models and everything else. It rejects nothing:
// whether an upstream takes a value is the upstream's call (operator decision
// 2026-12-10 — forward, upstream adjudicates).
//
//   - Modeled subfields — an effort that is a string, a format that is a
//     non-empty object — ride the registered carry (envelopeKey). They take
//     part in routing and translate on a cross-protocol hop: effort becomes
//     reasoning_effort, format becomes response_format.
//   - The rest — task_budget, unknown subfields, an effort that is not a
//     string, a format that is not an object — are unmodeled params like any
//     other, carried raw under a dotted name. An Anthropic-protocol upstream
//     gets them back inside output_config; across protocols they are stripped
//     with an audit record; each is counted in the unknown-param census.
//   - An output_config that is not an object is one plain unmodeled param. An
//     empty object carries nothing.
func admitOutputConfig(env *domain.ProtocolExtensions, name, envelopeKey string, v json.RawMessage) *domain.ProtocolExtensions {
	var fields map[string]json.RawMessage
	if json.Unmarshal(v, &fields) != nil || fields == nil {
		return carryRawParam(env, "anthropic", name, v)
	}
	modeled := make(map[string]json.RawMessage, 2)
	for k, raw := range fields {
		switch {
		case k == "effort" && isJSONString(raw), k == "format" && isJSONObject(raw):
			modeled[k] = raw
		default:
			env = carrySubParam(env, "anthropic", name, k, raw)
		}
	}
	if len(modeled) == 0 {
		return env
	}
	if env == nil {
		env = &domain.ProtocolExtensions{SourceProtocol: "anthropic"}
	}
	if env.Params == nil {
		env.Params = make(map[string]json.RawMessage)
	}
	if merged, err := json.Marshal(modeled); err == nil {
		env.Params[envelopeKey] = merged
	}
	return env
}

// isJSONString reports a JSON string; a null unmarshals into "" without error
// and is not one.
func isJSONString(raw json.RawMessage) bool {
	var s string
	return !isJSONNull(raw) && json.Unmarshal(raw, &s) == nil
}

func isJSONObject(raw json.RawMessage) bool {
	var probe map[string]json.RawMessage
	return json.Unmarshal(raw, &probe) == nil && len(probe) > 0
}

// admitReasoningObject admits the Responses-style `reasoning` object on the
// openai chat-completions surface. reasoning.effort is reasoning_effort by
// another name:
//   - published under EnvelopeReasoningEffort for the handler to lift into the
//     native field (LiftReasoningEffort), and
//   - envelope-ized into anthropic.output_config for anthropic upstreams (same
//     rule as the native param: values with an anthropic pair only).
//
// Every other subfield (summary, max_tokens, exclude, enabled…) is an
// unmodeled param carried raw under its dotted name, for the upstream to
// judge. A reasoning value that is not an object, or an effort that is not a
// string, has nothing to lift and is carried as sent.
//
// The one rejection left is the conflict (OpenRouter-compatible rule): both
// reasoning.effort and reasoning_effort present with different values. Two
// client fields that disagree is the client's inconsistency to fix, not the
// upstream's to adjudicate.
func admitReasoningObject(env *domain.ProtocolExtensions, top map[string]json.RawMessage, v json.RawMessage) (*domain.ProtocolExtensions, *AdmissionError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(v, &fields); err != nil || fields == nil {
		return carryRawParam(env, "openai", "reasoning", v), nil
	}
	for k, raw := range fields {
		if k != "effort" {
			env = carrySubParam(env, "openai", "reasoning", k, raw)
		}
	}
	raw, ok := fields["effort"]
	if !ok || isJSONNull(raw) {
		return env, nil
	}
	var effort string
	if err := json.Unmarshal(raw, &effort); err != nil {
		return carrySubParam(env, "openai", "reasoning", "effort", raw), nil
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
