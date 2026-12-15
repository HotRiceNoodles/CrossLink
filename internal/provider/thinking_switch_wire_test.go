package provider

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The thinking switch on the OpenAI wire: with a mapping's thinking_dialect on
// the envelope (service.ApplyRouteRequestOverrides puts it there, with the
// switch as dialect.enable_thinking), the client's thinking parameter leaves
// the wire and the switch takes its place in the upstream's own form.

const thinkingKwargDialect = "chat_template_kwargs.thinking"

func thinkingSwitchReq(t *testing.T, dialect, switchJSON string) *domain.OpenAIRequest {
	t.Helper()
	req := internalFromAnthropic(t, `{"model":"m","max_tokens":8,"thinking":{"type":"disabled","budget_tokens":2048},`+
		`"messages":[{"role":"user","content":"hi"}]}`)
	req.Extensions = &domain.ProtocolExtensions{SourceProtocol: "anthropic", ThinkingDialect: dialect}
	if switchJSON != "" {
		req.Extensions.Params = map[string]json.RawMessage{"dialect.enable_thinking": json.RawMessage(switchJSON)}
	}
	return req
}

func chatCapturingWire(t *testing.T, req *domain.OpenAIRequest) (map[string]json.RawMessage, []upstream.ParamStrip) {
	t.Helper()
	srv, last := captureServer(t, openAIChatOK)
	p := NewOpenAICompatible("oa", srv.URL, 10*time.Second)
	strips := new([]upstream.ParamStrip)
	_, err := p.Chat(upstream.WithStripSink(context.Background(), strips), req, "k")
	require.NoError(t, err)
	return last(), *strips
}

func TestOpenAIUpstream_ThinkingSwitchIsAChatTemplateKwarg(t *testing.T) {
	t.Parallel()

	for dialect, kwargs := range map[string]string{
		thinkingKwargDialect:                   `{"thinking":false}`,
		"chat_template_kwargs.enable_thinking": `{"enable_thinking":false}`,
	} {
		body, strips := chatCapturingWire(t, thinkingSwitchReq(t, dialect, `false`))
		assert.JSONEq(t, kwargs, string(body["chat_template_kwargs"]), dialect)
		assert.Nil(t, body["thinking"], "%s: the client's thinking parameter must leave the wire", dialect)
		assert.Nil(t, body["enable_thinking"], "%s: a nested switch is not also a top-level param", dialect)
		assert.Equal(t, []string{"thinking.budget_tokens"}, auditedNames(strips),
			"%s: what the switch could not carry is on the attempt's record", dialect)
	}
}

func TestOpenAIUpstream_ThinkingSwitchAsATopLevelBoolean(t *testing.T) {
	t.Parallel()

	body, strips := chatCapturingWire(t, thinkingSwitchReq(t, "enable_thinking", `false`))
	assert.JSONEq(t, `false`, string(body["enable_thinking"]))
	assert.Nil(t, body["chat_template_kwargs"])
	assert.Nil(t, body["thinking"])
	assert.Equal(t, []string{"thinking.budget_tokens"}, auditedNames(strips))
}

// Without a dialect nothing changes: the thinking parameter travels as it
// came, for the upstream to make of it what it will.
func TestOpenAIUpstream_WithoutADialectThinkingTravelsAsItCame(t *testing.T) {
	t.Parallel()

	body, strips := chatCapturingWire(t, thinkingSwitchReq(t, "", ""))
	assert.JSONEq(t, `{"type":"disabled","budget_tokens":2048}`, string(body["thinking"]))
	assert.Nil(t, body["enable_thinking"])
	assert.Nil(t, body["chat_template_kwargs"])
	assert.Empty(t, strips)
}

func TestOpenAIUpstream_ThinkingShapeTheGatewayDoesNotKnowIsLeftAlone(t *testing.T) {
	t.Parallel()

	req := internalFromAnthropic(t, `{"model":"m","max_tokens":8,"thinking":{"type":"between_tools","budget_tokens":2048},`+
		`"messages":[{"role":"user","content":"hi"}]}`)
	req.Extensions = &domain.ProtocolExtensions{SourceProtocol: "anthropic", ThinkingDialect: thinkingKwargDialect}

	body, strips := chatCapturingWire(t, req)
	assert.JSONEq(t, `{"type":"between_tools","budget_tokens":2048}`, string(body["thinking"]))
	assert.Nil(t, body["chat_template_kwargs"])
	assert.Empty(t, strips)
}

// An openai-inbound client that sent chat_template_kwargs keeps every kwarg it
// asked for beside the rendered switch — whatever decided the switch.
func TestOpenAIUpstream_CarriedTemplateKwargsSurviveTheRenderedSwitch(t *testing.T) {
	t.Parallel()

	newReq := func(switchJSON string) *domain.OpenAIRequest {
		req := internalFromOpenAI(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],`+
			`"thinking":{"type":"enabled"},"chat_template_kwargs":{"thinking":true,"top_k":5}}`)
		req.Extensions.ThinkingDialect = thinkingKwargDialect
		if switchJSON != "" {
			req.Extensions.Params = map[string]json.RawMessage{"dialect.enable_thinking": json.RawMessage(switchJSON)}
		}
		return req
	}

	// No switch on the envelope (the client named the kwarg itself): as sent.
	body, strips := chatCapturingWire(t, newReq(""))
	assert.JSONEq(t, `{"thinking":true,"top_k":5}`, string(body["chat_template_kwargs"]))
	assert.Nil(t, body["thinking"], "the parameter still leaves the wire: its kwarg stands in for it")
	assert.Empty(t, strips, "nothing of the parameter was dropped but the switch itself")

	// An admin override decided the switch: it wins its kwarg, the rest stays.
	body, _ = chatCapturingWire(t, newReq(`false`))
	assert.JSONEq(t, `{"thinking":false,"top_k":5}`, string(body["chat_template_kwargs"]))
	assert.Nil(t, body["thinking"])
}

// Newer vLLM builds serving a GLM template read the switch as reasoning_effort.
func TestOpenAIUpstream_ThinkingSwitchAsReasoningEffort(t *testing.T) {
	t.Parallel()

	for switchJSON, want := range map[string]string{`false`: `"low"`, `true`: `"high"`} {
		body, strips := chatCapturingWire(t, thinkingSwitchReq(t, "reasoning_effort", switchJSON))
		assert.JSONEq(t, want, string(body["reasoning_effort"]), switchJSON)
		for _, gone := range []string{"enable_thinking", "chat_template_kwargs", "thinking"} {
			assert.Nil(t, body[gone], "%s must not be on the wire: %v", gone, body)
		}
		assert.Equal(t, []string{"thinking.budget_tokens"}, auditedNames(strips))
	}
}

// The switch is the word on reasoning_effort: an output_config effort riding
// the same envelope (an admin decided the switch) does not overwrite it.
func TestOpenAIUpstream_ThinkingSwitchOutranksOutputConfigEffort(t *testing.T) {
	t.Parallel()

	req := thinkingSwitchReq(t, "reasoning_effort", `false`)
	req.Extensions.Params["anthropic.output_config"] = json.RawMessage(`{"effort":"high"}`)
	body, _ := chatCapturingWire(t, req)
	assert.JSONEq(t, `"low"`, string(body["reasoning_effort"]), "the decided switch wins")
	assert.Nil(t, body["output_config"])
}

// A client's own reasoning_effort says more than on/off: on a
// reasoning_effort route it reaches the upstream as it came.
func TestOpenAIUpstream_ClientEffortKeepsItsOwnValue(t *testing.T) {
	t.Parallel()

	req := thinkingSwitchReq(t, "reasoning_effort", "")
	req.ReasoningEffort = "medium"
	body, strips := chatCapturingWire(t, req)
	assert.JSONEq(t, `"medium"`, string(body["reasoning_effort"]))
	assert.Nil(t, body["thinking"], "the thinking object it outranked still leaves the wire")
	assert.Equal(t, []string{"thinking.budget_tokens"}, auditedNames(strips))
}

func TestOpenAIUpstream_ForwardedTopK(t *testing.T) {
	t.Parallel()

	// What ApplyRouteRequestOverrides leaves on the request for a mapping with
	// forward_top_k.
	req := internalFromAnthropic(t, `{"model":"m","max_tokens":8,"top_k":40,"messages":[{"role":"user","content":"hi"}]}`)
	req.Extensions = &domain.ProtocolExtensions{SourceProtocol: "anthropic",
		Params: map[string]json.RawMessage{"sampling.top_k": json.RawMessage(`40`)}}

	body, strips := chatCapturingWire(t, req)
	assert.JSONEq(t, `40`, string(body["top_k"]))
	assert.Empty(t, auditedNames(strips), "a forwarded top_k is not a strip")
}
