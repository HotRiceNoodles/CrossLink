package admission

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Admission tests on real raw bodies. Both surfaces are OPEN LISTS (gateway
// adaptation plan 2026-12-09): unmodeled fields of any shape are carried
// verbatim, beta tokens are all carried, and output_config is split rather
// than judged. The only rejection by name is the deny list of server-side
// capabilities (TestAdmit_DeniedServerSideParams).

func TestAdmit_Anthropic(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		beta    string
		wantRaw string // carried verbatim under envelope RawParams
	}{
		{"known params pass", `{"model":"claude-x","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"temperature":0.7,"top_k":40}`, "", ""},
		// Former reject-list entries: carried like any other unmodeled field.
		{"speed carried", `{"model":"m","speed":"fast"}`, "", "speed"},
		{"service_tier carried", `{"model":"m","service_tier":"auto"}`, "", "service_tier"},
		{"container carried", `{"model":"m","container":{"id":"c1"}}`, "", "container"},
		{"cache_control carried", `{"model":"m","cache_control":{"type":"ephemeral"}}`, "", "cache_control"},
		// Unmodeled fields, every shape.
		{"unknown scalar carried", `{"model":"m","verbosity":"low"}`, "", "verbosity"},
		{"unknown object carried", `{"model":"m","context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}}`, "", "context_management"},
		{"unknown array carried", `{"model":"m","attachments":[1,2]}`, "", "attachments"},
		{"unknown null carried", `{"model":"m","future_field":null}`, "", "future_field"},
		{"beta tokens all carried", `{"model":"m"}`, "fast-mode-2026-02-01", ""},
		{"empty beta header passes", `{"model":"m"}`, "  ", ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, err := Admit("anthropic", []byte(tc.body), tc.beta)
			if err != nil {
				t.Fatalf("the anthropic surface rejects nothing, got %v", err)
			}
			if tc.wantRaw == "" {
				return
			}
			if env == nil || env.SourceProtocol != "anthropic" {
				t.Fatalf("expected an anthropic envelope, got %v", env)
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.body), &top); err != nil {
				t.Fatal(err)
			}
			got, ok := env.RawParams[tc.wantRaw]
			if !ok || string(got) != string(top[tc.wantRaw]) {
				t.Fatalf("RawParams[%q] = %s, want verbatim %s", tc.wantRaw, got, top[tc.wantRaw])
			}
		})
	}
}

// output_config is split, never rejected (operator decision 2026-12-10 —
// forward, the upstream adjudicates): effort and format ride the registered
// carry, and every other subfield is an unmodeled param carried raw under a
// dotted name that is marked as nested.
func TestAdmit_OutputConfigSplit(t *testing.T) {
	t.Parallel()
	const format = `{"type":"json_schema","schema":{"type":"object"}}`
	cases := []struct {
		name string
		// the value of the top-level output_config field
		value string
		// modeled part on the envelope (Params); "" = absent
		wantModeled string
		// unmodeled subfields, RawParams name → verbatim JSON; nil = none
		wantRaw map[string]string
	}{
		{
			name:        "effort and format are modeled",
			value:       `{"effort":"high","format":` + format + `}`,
			wantModeled: `{"effort":"high","format":` + format + `}`,
		},
		{
			name:        "an effort outside the enum is still effort — the upstream judges the value",
			value:       `{"effort":"ultra"}`,
			wantModeled: `{"effort":"ultra"}`,
		},
		{
			name:    "task_budget is an unmodeled subfield",
			value:   `{"task_budget":{"total":64000}}`,
			wantRaw: map[string]string{"output_config.task_budget": `{"total":64000}`},
		},
		{
			name:        "modeled and unmodeled subfields coexist",
			value:       `{"effort":"low","task_budget":{"total":1},"future":true}`,
			wantModeled: `{"effort":"low"}`,
			wantRaw:     map[string]string{"output_config.task_budget": `{"total":1}`, "output_config.future": `true`},
		},
		{
			name:    "a non-string effort is forwarded as sent",
			value:   `{"effort":3}`,
			wantRaw: map[string]string{"output_config.effort": `3`},
		},
		{
			name:    "a format that is not an object is forwarded as sent",
			value:   `{"format":"json"}`,
			wantRaw: map[string]string{"output_config.format": `"json"`},
		},
		{
			name:  "an empty object carries nothing",
			value: `{}`,
		},
		{
			name:    "a non-object is one plain unmodeled param",
			value:   `"fast"`,
			wantRaw: map[string]string{"output_config": `"fast"`},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, err := Admit("anthropic", []byte(`{"model":"m","output_config":`+tc.value+`}`), "")
			if err != nil {
				t.Fatalf("output_config must never be rejected, got %v", err)
			}

			gotModeled := ""
			if env != nil {
				gotModeled = string(env.Params["anthropic.output_config"])
			}
			if tc.wantModeled == "" {
				if gotModeled != "" {
					t.Fatalf("nothing is modeled here, envelope carries %s", gotModeled)
				}
			} else if !jsonEqual(gotModeled, tc.wantModeled) {
				t.Fatalf("modeled = %s, want %s", gotModeled, tc.wantModeled)
			}

			gotRaw := map[string]string{}
			if env != nil {
				for k, v := range env.RawParams {
					gotRaw[k] = string(v)
				}
			}
			if len(gotRaw) != len(tc.wantRaw) {
				t.Fatalf("raw carry = %v, want %v", gotRaw, tc.wantRaw)
			}
			for name, want := range tc.wantRaw {
				if gotRaw[name] != want {
					t.Fatalf("RawParams[%q] = %s, want verbatim %s", name, gotRaw[name], want)
				}
				// A subfield is marked nested; a whole non-object is a plain param.
				if wantNested := name != "output_config"; env.NestedParams[name] != wantNested {
					t.Fatalf("NestedParams[%q] = %v, want %v", name, env.NestedParams[name], wantNested)
				}
			}
		})
	}
}

func jsonEqual(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

// The openai surface is an open list too: former reject-list entries and any
// other unmodeled field ride the raw carry verbatim.
func TestAdmit_OpenAI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		wantRaw string
	}{
		{"known params pass", `{"model":"gpt","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`, ""},
		{"prediction carried", `{"model":"gpt","prediction":{"content":"x"}}`, "prediction"},
		{"audio carried", `{"model":"gpt","audio":{"voice":"alloy"}}`, "audio"},
		{"modalities carried", `{"model":"gpt","modalities":["text","audio"]}`, "modalities"},
		{"service_tier carried", `{"model":"gpt","service_tier":"auto"}`, "service_tier"},
		{"unknown scalar carried", `{"model":"gpt","chat_prompt_cache_key":"k1"}`, "chat_prompt_cache_key"},
		{"unknown object carried", `{"model":"gpt","future_tool":{"a":1}}`, "future_tool"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, err := Admit("openai", []byte(tc.body), "")
			if err != nil {
				t.Fatalf("unexpected rejection: %v", err)
			}
			if tc.wantRaw == "" {
				return
			}
			if env == nil || env.SourceProtocol != "openai" {
				t.Fatalf("expected an openai envelope, got %v", env)
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.body), &top); err != nil {
				t.Fatal(err)
			}
			if got := string(env.RawParams[tc.wantRaw]); got != string(top[tc.wantRaw]) {
				t.Fatalf("RawParams[%q] = %s, want verbatim %s", tc.wantRaw, got, top[tc.wantRaw])
			}
		})
	}
}

func TestAdmit_MalformedBodyPassesThrough(t *testing.T) {
	t.Parallel()
	env, err := Admit("anthropic", []byte(`not json`), "")
	if err != nil || env != nil {
		t.Fatalf("malformed body must pass through to the struct gate, got env=%v err=%v", env, err)
	}
}

// TestAdmit_OutputConfigEffortCarried (Phase-1): every admitted enum value
// rides the envelope under anthropic.output_config, verbatim.
func TestAdmit_OutputConfigEffortCarried(t *testing.T) {
	t.Parallel()
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		body := `{"model":"m","output_config":{"effort":"` + effort + `"}}`
		env, err := Admit("anthropic", []byte(body), "")
		if err != nil {
			t.Fatalf("effort %q: unexpected rejection: %v", effort, err)
		}
		if env == nil || env.Params == nil {
			t.Fatalf("effort %q: expected envelope params, got %v", effort, env)
		}
		raw, ok := env.Params["anthropic.output_config"]
		if !ok {
			t.Fatalf("effort %q: anthropic.output_config missing from envelope", effort)
		}
		var got struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(raw, &got); err != nil || got.Effort != effort {
			t.Fatalf("effort %q: envelope carries %s", effort, raw)
		}
	}
	// The openai table does not register output_config: an openai client sending
	// the object is an unmodeled field there — carried raw, not validated as
	// the anthropic-side registered param.
	env, err := Admit("openai", []byte(`{"model":"g","output_config":{"effort":"high"}}`), "")
	if err != nil {
		t.Fatalf("unexpected rejection: %v", err)
	}
	if string(env.RawParams["output_config"]) != `{"effort":"high"}` {
		t.Fatalf("RawParams[output_config] = %s", env.RawParams["output_config"])
	}
	if _, registered := env.Params["anthropic.output_config"]; registered {
		t.Fatal("openai-side output_config must not be treated as the registered anthropic param")
	}
}

// TestAdmit_OutputConfigFormatCarried (Phase-2): format rides the envelope
// verbatim and coexists with effort.
func TestAdmit_OutputConfigFormatCarried(t *testing.T) {
	t.Parallel()
	formatJSON := `{"type":"json_schema","json_schema":{"name":"out","strict":true}}`
	body := `{"model":"m","output_config":{"effort":"high","format":` + formatJSON + `}}`
	env, err := Admit("anthropic", []byte(body), "")
	if err != nil {
		t.Fatalf("format+effort must pass: %v", err)
	}
	raw := env.Params["anthropic.output_config"]
	var got struct {
		Effort string          `json:"effort"`
		Format json.RawMessage `json:"format"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.Effort != "high" {
		t.Fatalf("envelope carries %s", raw)
	}
	var f map[string]any
	if err := json.Unmarshal(got.Format, &f); err != nil || f["type"] != "json_schema" {
		t.Fatalf("format must ride verbatim, got %s", got.Format)
	}
}

// TestAdmit_BetaTokensCarried: every anthropic-beta token rides the envelope
// Headers for the outbound half (provider setBetaHeader) — open list, no
// whitelist — deduped, and only when the client sent one.
func TestAdmit_BetaTokensCarried(t *testing.T) {
	t.Parallel()
	env, err := Admit("anthropic", []byte(`{"model":"m"}`), "context-management-2025-06-27")
	if err != nil {
		t.Fatalf("any token must pass: %v", err)
	}
	if env == nil || env.Headers["anthropic-beta"] != "context-management-2025-06-27" {
		t.Fatalf("envelope must carry the header, got %+v", env)
	}
	// Mixed tokens are all carried, in order, without duplicates.
	env, err = Admit("anthropic", []byte(`{"model":"m"}`), "compact-2026-01-12, fast-mode-2026-02-01 ,compact-2026-01-12")
	if err != nil {
		t.Fatalf("mixed header must pass: %v", err)
	}
	if env.Headers["anthropic-beta"] != "compact-2026-01-12,fast-mode-2026-02-01" {
		t.Fatalf("envelope header = %q", env.Headers["anthropic-beta"])
	}
	// No header sent → nothing carried.
	if env, err := Admit("anthropic", []byte(`{"model":"m"}`), "  "); err != nil || env != nil {
		t.Fatalf("no beta header must carry nothing, got env=%v err=%v", env, err)
	}
}

func TestProtocolExtensionsClone(t *testing.T) {
	t.Parallel()
	env := &domain.ProtocolExtensions{
		SourceProtocol:  "anthropic",
		Params:          map[string]json.RawMessage{"sampling.top_k": json.RawMessage(`40`)},
		Headers:         map[string]string{"anthropic-beta": "x"},
		RawParams:       map[string]json.RawMessage{"context_management": json.RawMessage(`{"edits":[]}`)},
		NestedParams:    map[string]bool{"output_config.task_budget": true},
		ThinkingDialect: "chat_template_kwargs.thinking",
	}
	cp := env.Clone()
	cp.ThinkingDialect = ""
	cp.Params["sampling.top_k"] = json.RawMessage(`999`)
	cp.Headers["anthropic-beta"] = "y"
	cp.RawParams["context_management"] = json.RawMessage(`{}`)
	cp.RawParams["new"] = json.RawMessage(`1`)
	delete(cp.NestedParams, "output_config.task_budget")
	cp.NestedParams["reasoning.summary"] = true
	if string(env.Params["sampling.top_k"]) != "40" || env.Headers["anthropic-beta"] != "x" ||
		string(env.RawParams["context_management"]) != `{"edits":[]}` || len(env.RawParams) != 1 ||
		!env.NestedParams["output_config.task_budget"] || len(env.NestedParams) != 1 ||
		env.ThinkingDialect != "chat_template_kwargs.thinking" {
		t.Fatal("Clone must deep-copy maps — mutating the copy must not leak into the original")
	}
	var nilEnv *domain.ProtocolExtensions
	if nilEnv.Clone() != nil {
		t.Fatal("nil envelope clones to nil")
	}
}

// TestAdmit_OpenAIReverseMapping (2026-11-26 checklist 已知问题 #1):
// openai-native reasoning_effort/response_format envelope-ize as
// anthropic.output_config so the anthropic-upstream translation and the
// governance chain inherit; wire behavior for openai upstreams is unchanged
// (the struct field keeps serializing — admission only adds the carry).
func TestAdmit_OpenAIReverseMapping(t *testing.T) {
	t.Parallel()
	formatJSON := `{"type":"json_schema","json_schema":{"name":"out","strict":true}}`
	env, err := Admit("openai", []byte(`{"model":"g","reasoning_effort":"high","response_format":`+formatJSON+`}`), "")
	if err != nil {
		t.Fatalf("reverse mapping must pass: %v", err)
	}
	if env == nil || env.SourceProtocol != "openai" {
		t.Fatalf("envelope expected with openai source, got %+v", env)
	}
	var oc struct {
		Effort string          `json:"effort"`
		Format json.RawMessage `json:"format"`
	}
	if err := json.Unmarshal(env.Params["anthropic.output_config"], &oc); err != nil || oc.Effort != "high" {
		t.Fatalf("effort not carried: %s", env.Params["anthropic.output_config"])
	}
	var f map[string]any
	if err := json.Unmarshal(oc.Format, &f); err != nil || f["type"] != "json_schema" {
		t.Fatalf("format not carried verbatim: %s", oc.Format)
	}
	// openai-only enum values (no anthropic pair) do NOT envelope-ize.
	env2, err := Admit("openai", []byte(`{"model":"g","reasoning_effort":"minimal"}`), "")
	if err != nil {
		t.Fatalf("minimal is a legal openai value: %v", err)
	}
	if env2 != nil && env2.Params != nil {
		if _, ok := env2.Params["anthropic.output_config"]; ok {
			t.Fatal("openai-only enum must not envelope-ize")
		}
	}
}

// TestAdmit_ReasoningObject: the Responses-style `reasoning` object on the
// chat-completions surface is reasoning_effort by another name. Conflict rule
// is OpenRouter's (only one sent → that value; both equal → pass; both
// different → reject). Every other subfield is an unmodeled param carried raw
// under a dotted, nested-marked name — forwarded, for the upstream to judge —
// and a reasoning value that has no effort to lift is carried as sent.
func TestAdmit_ReasoningObject(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		params     string            // appended to the prompt prefix
		wantLifted string            // published under EnvelopeReasoningEffort; "" = not published
		wantOC     string            // envelope-ized into anthropic.output_config; "" = not carried
		wantRaw    map[string]string // RawParams name → verbatim JSON; nil = none
	}{
		{"only reasoning.effort", `"reasoning":{"effort":"high"}`, "high", "high", nil},
		{"both sent and equal", `"reasoning_effort":"high","reasoning":{"effort":"high"}`, "high", "high", nil},
		{"openai-only value lifts but has no anthropic pair", `"reasoning":{"effort":"minimal"}`, "minimal", "", nil},
		{"other subfields are unmodeled params, forwarded as sent",
			`"reasoning":{"effort":"high","summary":"auto"}`, "high", "high", map[string]string{"reasoning.summary": `"auto"`}},
		{"several other subfields",
			`"reasoning":{"effort":"high","max_tokens":10,"exclude":true}`, "high", "high",
			map[string]string{"reasoning.max_tokens": `10`, "reasoning.exclude": `true`}},
		{"a non-string effort is forwarded as sent, not lifted",
			`"reasoning":{"effort":3}`, "", "", map[string]string{"reasoning.effort": `3`}},
		{"empty object carries nothing", `"reasoning":{}`, "", "", nil},
		{"null effort carries nothing", `"reasoning":{"effort":null}`, "", "", nil},
		{"native reasoning_effort alone publishes no lift", `"reasoning_effort":"low"`, "", "low", nil},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, err := Admit("openai", []byte(`{"model":"g",`+tc.params+`}`), "")
			if err != nil {
				t.Fatalf("unexpected rejection: %v", err)
			}
			if got, _ := ExtensionParam(env, EnvelopeReasoningEffort); got != tc.wantLifted {
				t.Fatalf("lifted effort = %q, want %q", got, tc.wantLifted)
			}
			var oc string
			if env != nil {
				var carried struct {
					Effort string `json:"effort"`
				}
				if raw, ok := env.Params["anthropic.output_config"]; ok {
					_ = json.Unmarshal(raw, &carried)
					oc = carried.Effort
				}
			}
			if oc != tc.wantOC {
				t.Fatalf("anthropic.output_config.effort = %q, want %q", oc, tc.wantOC)
			}
			gotRaw := map[string]string{}
			if env != nil {
				for k, v := range env.RawParams {
					gotRaw[k] = string(v)
				}
			}
			if len(gotRaw) != len(tc.wantRaw) || (len(tc.wantRaw) > 0 && !reflect.DeepEqual(gotRaw, tc.wantRaw)) {
				t.Fatalf("raw carry = %v, want %v", gotRaw, tc.wantRaw)
			}
			for name := range tc.wantRaw {
				if !env.NestedParams[name] {
					t.Fatalf("subfield %q must be marked nested", name)
				}
			}
		})
	}

	// The one rejection left: two client fields that disagree. The conflict
	// names both values so the client knows what to align.
	_, err := Admit("openai", []byte(`{"model":"g","reasoning_effort":"low","reasoning":{"effort":"high"}}`), "")
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if !strings.Contains(msg, "high vs reasoning_effort=low") || !strings.Contains(msg, "send only one or make them equal") {
		t.Fatalf("conflict message = %q", msg)
	}

	// A value with no effort to lift rides the raw carry as any other
	// unmodeled field: an array or null stays a plain top-level param.
	for _, want := range []string{"[1]", "null"} {
		env, err := Admit("openai", []byte(`{"model":"g","reasoning":`+want+`}`), "")
		if err != nil || string(env.RawParams["reasoning"]) != want || env.NestedParams["reasoning"] {
			t.Fatalf("reasoning %s must be carried verbatim as a plain param, got env=%v err=%v", want, env, err)
		}
	}

	// The anthropic surface does not model the object: it is an unmodeled field
	// there and rides the raw carry verbatim (open inbound list).
	env, err := Admit("anthropic", []byte(`{"model":"m","reasoning":{"effort":"high"}}`), "")
	if err != nil {
		t.Fatalf("reasoning object on the anthropic surface must be carried: %v", err)
	}
	if got := string(env.RawParams["reasoning"]); got != `{"effort":"high"}` {
		t.Fatalf("RawParams[reasoning] = %s", got)
	}
}

func TestLiftReasoningEffort(t *testing.T) {
	t.Parallel()
	env, err := Admit("openai", []byte(`{"model":"g","reasoning":{"effort":"high"}}`), "")
	if err != nil {
		t.Fatal(err)
	}
	req := &domain.OpenAIRequest{}
	LiftReasoningEffort(req, env)
	if req.ReasoningEffort != "high" {
		t.Fatalf("lifted into native field = %q, want high", req.ReasoningEffort)
	}
	// A client-sent reasoning_effort is never overwritten.
	native := &domain.OpenAIRequest{ReasoningEffort: "low"}
	LiftReasoningEffort(native, env)
	if native.ReasoningEffort != "low" {
		t.Fatalf("native reasoning_effort overwritten: %q", native.ReasoningEffort)
	}
	// No carry → untouched (and nil-safe).
	plain := &domain.OpenAIRequest{}
	LiftReasoningEffort(plain, nil)
	LiftReasoningEffort(nil, env)
	if plain.ReasoningEffort != "" {
		t.Fatalf("request without carry changed: %q", plain.ReasoningEffort)
	}
}

// The deny list (deniedParams): the two server-side capabilities that are not
// "a field the upstream might know". Rejected by name with the reason, on the
// surface that sends them; anything else — a look-alike name, the same name on
// the other surface — is still forwarded for the upstream to judge.
func TestAdmit_DeniedServerSideParams(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ source, body, param, wantReason string }{
		{"openai", `{"model":"gpt","messages":[{"role":"user","content":"hi"}],"web_search_options":{}}`, "web_search_options", "server-side web search"},
		{"openai", `{"model":"gpt","web_search_options":{"search_context_size":"high"},"future_flag":1}`, "web_search_options", "server-side web search"},
		{"anthropic", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"mcp_servers":[{"type":"url","url":"https://x","name":"s"}]}`, "mcp_servers", "connect to servers named in the request"},
	} {
		env, err := Admit(tc.source, []byte(tc.body), "")
		ae, ok := err.(*AdmissionError)
		if !ok || env != nil {
			t.Fatalf("%s %s: expected a rejection and no envelope, got env=%v err=%v", tc.source, tc.param, env, err)
		}
		if ae.Param != tc.param || ae.Reason != "not_allowed" {
			t.Fatalf("param/reason = %q/%q, want %q/not_allowed", ae.Param, ae.Reason, tc.param)
		}
		msg := err.Error()
		if !strings.Contains(msg, fmt.Sprintf("parameter %q is not allowed on this gateway: ", tc.param)) ||
			!strings.Contains(msg, tc.wantReason) || !strings.Contains(msg, "remove it from the request") {
			t.Fatalf("message = %q", msg)
		}
	}

	// Exact name, and only on the surface that sends it.
	for _, tc := range []struct{ source, body, wantRaw string }{
		{"openai", `{"model":"gpt","web_search_options_v2":{"a":1}}`, "web_search_options_v2"},
		{"openai", `{"model":"gpt","mcp_servers":[{"type":"url","url":"https://x"}]}`, "mcp_servers"},
		{"anthropic", `{"model":"m","web_search_options":{}}`, "web_search_options"},
	} {
		env, err := Admit(tc.source, []byte(tc.body), "")
		if err != nil || env == nil || string(env.RawParams[tc.wantRaw]) == "" {
			t.Fatalf("%s %s: must be carried as an unmodeled field, got env=%v err=%v", tc.source, tc.wantRaw, env, err)
		}
	}

	if got := DeniedParams(); !reflect.DeepEqual(got, []string{"mcp_servers", "web_search_options"}) {
		t.Fatalf("DeniedParams() = %v, want the deny list sorted", got)
	}
}

// The deny list keeps the refused value: the census records the name and its
// shape, never the value.
func TestRefused(t *testing.T) {
	t.Parallel()
	_, err := Admit("openai", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}],"web_search_options":{"search_context_size":"high"}}`), "")
	name, raw, ok := Refused(err)
	require.True(t, ok)
	assert.Equal(t, "web_search_options", name)
	assert.JSONEq(t, `{"search_context_size":"high"}`, string(raw))

	// Any other rejection, a nil error and a non-admission error are not refusals.
	_, err = Admit("openai", []byte(`{"model":"gpt","enable_thinking":"yes"}`), "")
	_, _, ok = Refused(err)
	assert.False(t, ok, "a malformed registered param is not an unknown one")
	_, _, ok = Refused(nil)
	assert.False(t, ok)
	_, _, ok = Refused(errors.New("boom"))
	assert.False(t, ok)
}

// /v1/responses has no gate: every top-level field the request struct does
// not model is listed for the census, and nothing is ever rejected.
func TestAdmitResponses(t *testing.T) {
	t.Parallel()
	env := AdmitResponses([]byte(`{"model":"gpt-5","input":"hi","stream":true,"store":false,` +
		`"service_tier":"priority","prompt_cache_key":"k1","context_management":{"edits":[]},"future_flag":1}`))
	keys := make([]string, 0, len(env.RawParams))
	for name := range env.RawParams {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	assert.Equal(t, []string{"context_management", "future_flag", "prompt_cache_key", "service_tier"}, keys,
		"only what the struct does not model")
	assert.Equal(t, `"priority"`, string(env.RawParams["service_tier"]), "carried verbatim")
	assert.JSONEq(t, `{"edits":[]}`, string(env.RawParams["context_management"]))
	assert.Equal(t, SourceResponses, env.SourceProtocol)

	assert.Nil(t, AdmitResponses(nil), "an empty body carries nothing")
	assert.Nil(t, AdmitResponses([]byte(`[1,2]`)), "a non-object body is the struct gate's to report")
	// Nothing unmodeled: no envelope at all (the census treats nil as "nothing to count").
	assert.Nil(t, AdmitResponses([]byte(`{"model":"m","input":"hi","max_output_tokens":8}`)))
}

// Drift guard: the hand-kept tables of the two chat surfaces must cover every
// top-level JSON name of the request struct they mirror. A struct field that
// is missing from its table would be treated as an unmodeled field and
// forwarded twice — once by the struct, once by the raw carry.
func TestKnownTablesMirrorTheRequestStructs(t *testing.T) {
	t.Parallel()
	for source, v := range map[string]any{
		"anthropic": domain.AnthropicRequest{},
		"openai":    domain.OpenAIRequest{},
	} {
		for field := range modeledFields(v) {
			assert.True(t, knownTopLevelParams[source][field],
				"%s: struct field %q is missing from knownTopLevelParams", source, field)
		}
	}
	assert.Equal(t, responsesModeledFields, modeledFields(domain.ResponsesRequest{}))
}
