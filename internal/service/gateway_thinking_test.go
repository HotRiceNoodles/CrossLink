package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// A mapping's thinking_dialect (execution half): the client's thinking
// parameter becomes the switch this upstream reads, in the wire form it reads
// it in. The precedence among the things that may decide the switch is the
// M3.2 order — the client's explicit word for the upstream, then what the
// gateway derives from its generic parameter; an admin override above both.

const switchKey = "dialect.enable_thinking"

const templateKwargDialect = "chat_template_kwargs.thinking"

func thinkingRoute(adapter, dialect string, overrides map[string]any, allowed []string) *router.RouteResult {
	return &router.RouteResult{
		ProviderRow:       &model.Provider{AdapterType: adapter},
		ThinkingDialect:   dialect,
		RequestOverrides:  overrides,
		AllowedExtensions: allowed,
	}
}

func requestWithThinking(thinking string, ext *domain.ProtocolExtensions) *domain.OpenAIRequest {
	req := &domain.OpenAIRequest{Model: "m", MaxTokens: i64p(8), Extensions: ext,
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	if thinking != "" {
		req.Thinking = json.RawMessage(thinking)
	}
	return req
}

// switchOnWire reads the switch the route put on the envelope as
// dialect.enable_thinking; absent when nothing decided it.
func switchOnWire(t *testing.T, req *domain.OpenAIRequest) (any, bool) {
	t.Helper()
	raw, ok := req.Extensions.Params[switchKey]
	if !ok {
		return nil, false
	}
	var on bool
	require.NoError(t, json.Unmarshal(raw, &on), "the switch is a boolean on the envelope")
	return on, true
}

func TestApplyRouteRequestOverrides_ThinkingDialectDerivesTheSwitch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		thinking string
		want     bool
	}{
		{`{"type":"disabled"}`, false},
		{`{"type":"enabled","budget_tokens":2048}`, true},
		{`{"type":"adaptive"}`, true},
		{`false`, false},
	} {
		req := requestWithThinking(tc.thinking, &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
		ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))
		got, ok := switchOnWire(t, req)
		require.True(t, ok, tc.thinking)
		assert.Equal(t, tc.want, got, tc.thinking)
		assert.Equal(t, templateKwargDialect, req.Extensions.ThinkingDialect)
		assert.Equal(t, tc.thinking, string(req.Thinking),
			"the parameter stays on the internal request: the adapter checkpoint takes it off the wire")
	}
}

func TestApplyRouteRequestOverrides_ThinkingDialectWithoutAThinkingParameter(t *testing.T) {
	t.Parallel()

	// The inbound carried nothing: no envelope at all.
	req := requestWithThinking("", nil)
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))

	assert.Equal(t, templateKwargDialect, req.Extensions.ThinkingDialect,
		"stamped all the same: an admin enable_thinking override renders in it")
	if _, decided := switchOnWire(t, req); decided {
		t.Fatal("nothing is injected when the client sent no thinking parameter: the upstream default stands")
	}
}

func TestApplyRouteRequestOverrides_ThinkingDialectLeavesUnknownShapesAlone(t *testing.T) {
	t.Parallel()

	req := requestWithThinking(`{"type":"between_tools"}`, &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))

	if _, decided := switchOnWire(t, req); decided {
		t.Fatal("a thinking parameter that is not a switch is the upstream's to judge, not something to derive from")
	}
}

func TestApplyRouteRequestOverrides_AdminThinkingOverrideWins(t *testing.T) {
	t.Parallel()

	req := requestWithThinking(`{"type":"disabled"}`, &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect,
		map[string]any{"enable_thinking": true}, nil))

	got, ok := switchOnWire(t, req)
	require.True(t, ok)
	assert.Equal(t, true, got, "the admin's value wins over the client's")
}

func TestApplyRouteRequestOverrides_ClientEnableThinkingAndTheDerivedSwitch(t *testing.T) {
	t.Parallel()

	newReq := func() *domain.OpenAIRequest {
		// The client sent both a thinking object and enable_thinking; admission
		// carried the latter.
		return requestWithThinking(`{"type":"disabled"}`, &domain.ProtocolExtensions{SourceProtocol: "openai",
			Params: map[string]json.RawMessage{switchKey: json.RawMessage(`true`)}})
	}

	req := newReq()
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, []string{"enable_thinking"}))
	got, _ := switchOnWire(t, req)
	assert.Equal(t, true, got, "the client's own enable_thinking, admitted on an opted-in route, outranks what is derived from thinking")

	// No allowed_extensions — but the route declares a dialect, and that
	// declaration is the opt-in: the client's enable_thinking still stands.
	req = newReq()
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))
	got, _ = switchOnWire(t, req)
	assert.Equal(t, true, got, "a declared dialect takes the switch whatever name it arrived under")

	// Without a dialect the old rule is untouched: no opt-in, stripped.
	req = newReq()
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", "", nil, nil))
	if _, kept := switchOnWire(t, req); kept {
		t.Fatal("no dialect and no opt-in: the client's enable_thinking must not ride")
	}
}

// The client's reasoning_effort is the unified control: whatever spelling a
// route's switch has, a low effort turns thinking off and any other effort
// turns it on — and it outranks the thinking object.
func TestApplyRouteRequestOverrides_ReasoningEffortDrivesTheSwitch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		effort string
		want   bool
	}{
		{"low", false},
		{"none", false},
		{"medium", true},
		{"high", true},
		{"xhigh", true},
	} {
		req := requestWithThinking(`{"type":"enabled"}`, &domain.ProtocolExtensions{SourceProtocol: "openai"})
		req.ReasoningEffort = tc.effort
		ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))
		got, decided := switchOnWire(t, req)
		require.True(t, decided, tc.effort)
		assert.Equal(t, tc.want, got, "effort %s outranks the thinking object", tc.effort)
	}

	// An Anthropic client's output_config.effort is the same request.
	req := requestWithThinking(`{"type":"enabled"}`, &domain.ProtocolExtensions{SourceProtocol: "anthropic",
		Params: map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"low"}`)}})
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))
	got, _ := switchOnWire(t, req)
	assert.Equal(t, false, got)
}

func TestApplyRouteRequestOverrides_ReasoningEffortDialect(t *testing.T) {
	t.Parallel()

	const glm = "reasoning_effort"

	// An Anthropic client's thinking object becomes the effort.
	for _, tc := range []struct {
		thinking string
		want     bool
	}{
		{`{"type":"disabled"}`, false},
		{`{"type":"enabled","budget_tokens":1024}`, true},
	} {
		req := requestWithThinking(tc.thinking, &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
		ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", glm, nil, nil))
		got, decided := switchOnWire(t, req)
		require.True(t, decided, tc.thinking)
		assert.Equal(t, tc.want, got, tc.thinking)
	}

	// The client's own reasoning_effort already says more than on/off: the
	// gateway leaves it alone.
	req := requestWithThinking(`{"type":"enabled"}`, &domain.ProtocolExtensions{SourceProtocol: "openai"})
	req.ReasoningEffort = "medium"
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", glm, nil, nil))
	if _, overridden := switchOnWire(t, req); overridden {
		t.Fatal("a client-sent reasoning_effort is the switch already: nothing to derive")
	}

	// An admin override is the word, over the client's effort.
	req = requestWithThinking("", &domain.ProtocolExtensions{SourceProtocol: "openai"})
	req.ReasoningEffort = "high"
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", glm,
		map[string]any{"enable_thinking": false}, nil))
	got, _ := switchOnWire(t, req)
	assert.Equal(t, false, got, "the admin's value wins over the client's effort")
}

func TestApplyRouteRequestOverrides_ForwardTopK(t *testing.T) {
	t.Parallel()

	topK := 40
	newReq := func() *domain.OpenAIRequest {
		req := requestWithThinking("", &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
		req.InboundSamplingMeta = &domain.InboundSamplingMeta{TopK: &topK}
		return req
	}

	req := newReq()
	ApplyRouteRequestOverrides(req, &router.RouteResult{
		ProviderRow: &model.Provider{AdapterType: "openai_compatible"}, ForwardTopK: true,
	})
	assert.JSONEq(t, `40`, string(req.Extensions.Params["sampling.top_k"]))

	// Off by default, and off for an adapter that cannot render it.
	req = newReq()
	ApplyRouteRequestOverrides(req, &router.RouteResult{ProviderRow: &model.Provider{AdapterType: "openai_compatible"}})
	assert.NotContains(t, req.Extensions.Params, "sampling.top_k")

	req = newReq()
	ApplyRouteRequestOverrides(req, &router.RouteResult{
		ProviderRow: &model.Provider{AdapterType: "anthropic"}, ForwardTopK: true,
	})
	assert.NotContains(t, req.Extensions.Params, "sampling.top_k", "an Anthropic upstream takes top_k natively")
}

func TestApplyRouteRequestOverrides_ClientSpokenTemplateKwarg(t *testing.T) {
	t.Parallel()

	// The client named the upstream's kwarg itself, and a same-protocol carry
	// reaches the wire: its word stands.
	req := requestWithThinking(`{"type":"disabled"}`, &domain.ProtocolExtensions{SourceProtocol: "openai",
		RawParams: map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"thinking":true,"top_k":5}`)}})
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))
	if _, derived := switchOnWire(t, req); derived {
		t.Fatal("the carried chat_template_kwargs already names the kwarg: nothing to derive")
	}

	// Cross protocol the same object is stripped at the bridge, whatever it
	// names: there the switch must be derived.
	req = requestWithThinking(`{"type":"disabled"}`, &domain.ProtocolExtensions{SourceProtocol: "anthropic",
		RawParams: map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"thinking":true}`)}})
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", templateKwargDialect, nil, nil))
	got, derived := switchOnWire(t, req)
	require.True(t, derived)
	assert.Equal(t, false, got)
}

func TestApplyRouteRequestOverrides_ThinkingDialectOnlyWhereItCanRender(t *testing.T) {
	t.Parallel()

	// An Anthropic-protocol upstream takes the thinking parameter as it came.
	req := requestWithThinking(`{"type":"disabled"}`, &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
	ApplyRouteRequestOverrides(req, thinkingRoute("anthropic", templateKwargDialect, nil, nil))
	assert.Empty(t, req.Extensions.ThinkingDialect)
	if _, decided := switchOnWire(t, req); decided {
		t.Fatal("no switch for an adapter that does not render it")
	}

	// A mapping that declared none: today's wire, whatever the adapter.
	req = requestWithThinking(`{"type":"disabled"}`, &domain.ProtocolExtensions{SourceProtocol: "anthropic"})
	ApplyRouteRequestOverrides(req, thinkingRoute("openai_compatible", "", nil, nil))
	assert.Empty(t, req.Extensions.ThinkingDialect)
	if _, decided := switchOnWire(t, req); decided {
		t.Fatal("no dialect, no derived switch")
	}
}

// ---- End to end over the real GatewayService loop, translator and adapter ----

func anthropicReqOf(t *testing.T, body string) *domain.AnthropicRequest {
	t.Helper()
	env, err := admission.Admit("anthropic", []byte(body), "")
	require.NoError(t, err)
	var req domain.AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	req.Extensions = env
	return &req
}

func thinkingDialectService(t *testing.T, extraConfig string) (*GatewayService, *capturedRequest) {
	t.Helper()
	srv, cr := openAIUpstream(t, http.StatusOK)
	reg := provider.NewRegistry()
	reg.Register("oa", provider.NewOpenAICompatible("oa", srv.URL, 5*time.Second))
	repo := &mockRepo{data: map[string][]model.ProviderModel{
		"ds": {{
			ID: 71, ModelName: "ds", ProviderModel: "deepseek-v4.1-flash", Weight: 1, Status: 1,
			Provider:    model.Provider{Name: "oa", Status: 1, ID: 71, AdapterType: "openai_compatible"},
			ExtraConfig: datatypes.JSON(extraConfig),
		}},
	}}
	resolver := router.NewResolver(reg, repo, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewGatewayService(resolver, reg, nil, nil, nil), cr
}

func templateKwargOnWire(t *testing.T, cr *capturedRequest, kwarg string) any {
	t.Helper()
	kwargs, ok := cr.last()["chat_template_kwargs"].(map[string]any)
	require.True(t, ok, "upstream body: %v", cr.last())
	for _, gone := range []string{"thinking", "enable_thinking"} {
		assert.Nil(t, cr.last()[gone], "%s must not be on the wire", gone)
	}
	return kwargs[kwarg]
}

func TestFourWay_ThinkingDialect_TranslatesTheSwitch(t *testing.T) {
	t.Parallel()

	svc, cr := thinkingDialectService(t, `{"thinking_dialect":"chat_template_kwargs.thinking"}`)
	for _, stream := range []bool{false, true} {
		lane := fmt.Sprintf("stream=%v", stream)
		req := anthropicReqOf(t, fmt.Sprintf(`{"model":"ds","max_tokens":32,"stream":%t,`+
			`"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled","budget_tokens":2048}}`, stream))
		if stream {
			_, err := svc.StreamChat(context.Background(), req, func(_ context.Context, _ StreamEvent) bool { return true }, "", 0)
			require.NoError(t, err, lane)
		} else {
			if _, err := svc.Chat(context.Background(), req, "", 0); err != nil {
				t.Fatalf("%s: Chat: %v", lane, err)
			}
		}
		assert.Equal(t, false, templateKwargOnWire(t, cr, "thinking"), lane)
	}
}

func TestFourWay_ThinkingDialect_QwenTemplateAndAdminOverride(t *testing.T) {
	t.Parallel()

	svc, cr := thinkingDialectService(t, `{"thinking_dialect":"chat_template_kwargs.enable_thinking"}`)
	if _, err := svc.Chat(context.Background(), anthropicReqOf(t, `{"model":"ds","max_tokens":32,`+
		`"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`), "", 0); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	assert.Equal(t, false, templateKwargOnWire(t, cr, "enable_thinking"))

	// The admin's enable_thinking override follows the same dialect, and wins
	// over a client that asked for thinking.
	svc, cr = thinkingDialectService(t, `{"thinking_dialect":"chat_template_kwargs.thinking","request_overrides":{"enable_thinking":false}}`)
	if _, err := svc.Chat(context.Background(), anthropicReqOf(t, `{"model":"ds","max_tokens":32,`+
		`"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled"}}`), "", 0); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	assert.Equal(t, false, templateKwargOnWire(t, cr, "thinking"))
}

func TestFourWay_Thinking_NoDialectTravelsAsItCame(t *testing.T) {
	t.Parallel()

	svc, cr := thinkingDialectService(t, `{}`)
	if _, err := svc.Chat(context.Background(), anthropicReqOf(t, `{"model":"ds","max_tokens":32,`+
		`"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`), "", 0); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	last := cr.last()
	if want, ok := last["thinking"].(map[string]any); !ok || want["type"] != "disabled" {
		t.Fatalf("without a dialect the thinking parameter must travel as it came, got %v", last)
	}
	for _, absent := range []string{"chat_template_kwargs", "enable_thinking"} {
		if _, has := last[absent]; has {
			t.Fatalf("%s must not be invented without a dialect", absent)
		}
	}
}

// A GLM template on a newer vLLM reads the switch as reasoning_effort: an
// Anthropic client's thinking object must arrive as that.
func TestFourWay_ThinkingDialect_ReasoningEffortSwitch(t *testing.T) {
	t.Parallel()

	svc, cr := thinkingDialectService(t, `{"thinking_dialect":"reasoning_effort"}`)
	for _, tc := range []struct {
		thinking string
		want     string
	}{
		{`{"type":"disabled"}`, "low"},
		{`{"type":"enabled","budget_tokens":1024}`, "high"},
	} {
		if _, err := svc.Chat(context.Background(), anthropicReqOf(t, `{"model":"ds","max_tokens":32,`+
			`"messages":[{"role":"user","content":"hi"}],"thinking":`+tc.thinking+`}`), "", 0); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		last := cr.last()
		assert.Equal(t, tc.want, last["reasoning_effort"], tc.thinking)
		for _, gone := range []string{"thinking", "enable_thinking", "chat_template_kwargs"} {
			assert.Nil(t, last[gone], "%s must not be on the wire: %v", gone, last)
		}
	}
}

// A mapping that forwards top_k puts an Anthropic client's top_k on the
// OpenAI wire; one that does not leaves the documented drop in place.
func TestFourWay_ForwardTopK(t *testing.T) {
	t.Parallel()

	body := `{"model":"ds","max_tokens":32,"top_k":40,"messages":[{"role":"user","content":"hi"}]}`
	svc, cr := thinkingDialectService(t, `{"forward_top_k":true}`)
	if _, err := svc.Chat(context.Background(), anthropicReqOf(t, body), "", 0); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	assert.Equal(t, float64(40), cr.last()["top_k"])

	svc, cr = thinkingDialectService(t, `{}`)
	if _, err := svc.Chat(context.Background(), anthropicReqOf(t, body), "", 0); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	assert.Nil(t, cr.last()["top_k"], "off by default: top_k does not reach a strict OpenAI-compatible upstream")
}
