package provider

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A cross-protocol hop drops the params the upstream's wire has no form for.
// They are known to the gateway, so they are not in the census, but the
// client set them on purpose and must be able to see that they did not reach
// the model: each leaves an audit record on the attempt.

// internalFromOpenAI runs an openai-inbound body through admission and parses
// it the way the handler does.
func internalFromOpenAI(t *testing.T, body string) *domain.OpenAIRequest {
	t.Helper()
	env, err := admission.Admit("openai", []byte(body), "")
	require.NoError(t, err)
	var req domain.OpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	req.Extensions = env
	admission.LiftReasoningEffort(&req, env)
	return &req
}

// internalFromAnthropic runs an anthropic-inbound body through admission and
// the forward translation.
func internalFromAnthropic(t *testing.T, body string) *domain.OpenAIRequest {
	t.Helper()
	env, err := admission.Admit("anthropic", []byte(body), "")
	require.NoError(t, err)
	var req domain.AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	req.Extensions = env
	internal, err := translator.AnthropicToOpenAI(&req, "")
	require.NoError(t, err)
	return internal
}

// auditedNames lists the params of the strip records carrying the cross-protocol
// reason, sorted.
func auditedNames(strips []upstream.ParamStrip) []string {
	var out []string
	for _, s := range strips {
		if s.Reason == crossProtocolStripReason {
			out = append(out, s.Param)
		}
	}
	sort.Strings(out)
	return out
}

func TestAnthropicUpstream_AuditsOpenAIParamsItCannotCarry(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, anthropicMsgOK)
	p, err := NewAnthropicProvider("an", srv.URL, "k", []byte(`{"api_version":"2026-10-21"}`), 10*time.Second)
	require.NoError(t, err)

	req := internalFromOpenAI(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],`+
		`"n":2,"frequency_penalty":0.5,"presence_penalty":0.25,"seed":7,"logprobs":true,"top_logprobs":3,`+
		`"logit_bias":{"42":10},"store":true,"parallel_tool_calls":false,`+
		`"reasoning_effort":"minimal","response_format":{"type":"json_object"}}`)

	for _, stream := range []bool{false, true} {
		strips := new([]upstream.ParamStrip)
		ctx, cancel := context.WithCancel(upstream.WithStripSink(context.Background(), strips))
		if stream {
			ch, err := p.StreamChat(ctx, req, "k")
			require.NoError(t, err)
			cancel()
			for range ch {
			}
		} else {
			_, err := p.Chat(ctx, req, "k")
			cancel()
			require.NoError(t, err)
		}

		assert.Equal(t, []string{
			"frequency_penalty", "logit_bias", "logprobs", "n", "parallel_tool_calls",
			"presence_penalty", "reasoning_effort", "response_format", "seed", "store", "top_logprobs",
		}, auditedNames(*strips), "stream=%v: one record per param the Anthropic wire cannot take", stream)
	}

	body := last()
	// None of it is on the wire — including output_config, since a "minimal"
	// effort and a json_object format have no Anthropic form to travel in.
	for _, gone := range []string{"frequency_penalty", "presence_penalty", "seed", "logprobs", "top_logprobs",
		"logit_bias", "store", "n", "parallel_tool_calls", "output_config"} {
		assert.Nil(t, body[gone], "%s must not be on the wire", gone)
	}
}

func TestAnthropicUpstream_NoAuditForWhatItCarries(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, anthropicMsgOK)
	p, err := NewAnthropicProvider("an", srv.URL, "k", []byte(`{"api_version":"2026-10-21"}`), 10*time.Second)
	require.NoError(t, err)

	// Values equal to the protocol default change nothing; effort and format
	// with an Anthropic pair ride output_config; parallel_tool_calls is mapped
	// alongside tool_choice.
	req := internalFromOpenAI(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],`+
		`"n":1,"logprobs":false,"store":false,"parallel_tool_calls":false,"tool_choice":"auto",`+
		`"reasoning_effort":"high","response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"}}}}`)

	strips := new([]upstream.ParamStrip)
	_, err = p.Chat(upstream.WithStripSink(context.Background(), strips), req, "k")
	require.NoError(t, err)
	assert.Empty(t, auditedNames(*strips))
	body := last()
	assert.JSONEq(t, `{"effort":"high","format":{"type":"json_schema","schema":{"type":"object"}}}`,
		string(body["output_config"]), "what has an Anthropic form is translated, not dropped")
}

func TestOpenAIUpstream_AuditsTopKItCannotCarry(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, openAIChatOK)
	azure, err := NewAzureOpenAIProvider("az", srv.URL, "k", []byte(`{"deployment_name":"dep"}`), 10*time.Second)
	require.NoError(t, err)

	// top_k rides the internal request (InboundSamplingMeta); no OpenAI wire has it.
	req := internalFromAnthropic(t, `{"model":"m","max_tokens":8,"top_k":40,"messages":[{"role":"user","content":"hi"}]}`)
	for name, adapter := range map[string]Provider{
		"openai_compatible": NewOpenAICompatible("oa", srv.URL, 10*time.Second),
		"azure_openai":      azure,
	} {
		strips := new([]upstream.ParamStrip)
		_, err := adapter.Chat(upstream.WithStripSink(context.Background(), strips), req, "k")
		require.NoError(t, err, name)
		assert.Equal(t, []string{"top_k"}, auditedNames(*strips), name)
		body := last()
		assert.Nil(t, body["top_k"], "%s: top_k must not leak onto the OpenAI wire", name)
	}

	// An openai-native request carries no top_k: nothing to record.
	native := internalFromOpenAI(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"top_p":0.9}`)
	strips := new([]upstream.ParamStrip)
	_, err = NewOpenAICompatible("oa", srv.URL, 10*time.Second).Chat(upstream.WithStripSink(context.Background(), strips), native, "k")
	require.NoError(t, err)
	assert.Empty(t, *strips)
}
