package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// output_config wire tests (2026-11-25 checklist §6/§8, revised 2026-12-10):
// an Anthropic-protocol upstream receives output_config whatever its version,
// and an OpenAI-protocol upstream gets effort translated to reasoning_effort.

func effortEnvelope(effort string) *domain.ProtocolExtensions {
	return &domain.ProtocolExtensions{
		SourceProtocol: "anthropic",
		Params:         map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"` + effort + `"}`)},
	}
}

func anthropicOKBody(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "m",
		"content":     []any{map[string]any{"type": "text", "text": "ok"}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": 1, "output_tokens": 1},
	})
}

func TestAnthropicEffort_MergedOnWire(t *testing.T) {
	t.Parallel()
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(raw)
		_ = json.Unmarshal(raw, &gotBody)
		anthropicOKBody(w)
	}))
	defer server.Close()

	p, err := NewAnthropicProvider("an", server.URL, "k", []byte(`{"api_version":"2026-10-21"}`), 10*time.Second)
	require.NoError(t, err)
	req := &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = effortEnvelope("xhigh")

	_, err = p.Chat(context.Background(), req, "k")
	require.NoError(t, err)

	oc, ok := gotBody["output_config"].(map[string]any)
	require.True(t, ok, "outbound body must carry output_config, got %v", gotBody)
	assert.Equal(t, "xhigh", oc["effort"])
}

func TestAnthropicEffort_ForwardedWhateverTheVersion(t *testing.T) {
	t.Parallel()
	var bodyText string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyText = string(raw)
		anthropicOKBody(w)
	}))
	defer server.Close()

	// Default version 2023-06-01 is not in the capability table's effort
	// list. That no longer matters: output_config goes out all the same, and
	// whether the upstream takes it is the upstream's call.
	p, err := NewAnthropicProvider("an", server.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	req := &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = effortEnvelope("high")

	var strips []upstream.ParamStrip
	ctx := upstream.WithStripSink(context.Background(), &strips)
	_, err = p.Chat(ctx, req, "k")
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(bodyText), &got))
	oc, ok := got["output_config"].(map[string]any)
	require.True(t, ok, "a legacy-version upstream receives output_config too, got %s", bodyText)
	assert.Equal(t, "high", oc["effort"])
	assert.Empty(t, strips, "forwarding is not a strip")
}

func TestOpenAICompatible_EffortTranslatedToReasoningEffort(t *testing.T) {
	t.Parallel()
	req := &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = effortEnvelope("medium")

	var top map[string]any
	require.NoError(t, json.Unmarshal(marshalChatBodyWithExtensions(context.Background(), "test", req), &top))
	assert.Equal(t, "medium", top["reasoning_effort"], "effort must translate to reasoning_effort")
	_, hasOC := top["output_config"]
	assert.False(t, hasOC, "raw output_config object must NOT leak onto the openai wire")

	// Identity path regression: enable_thinking keeps merging verbatim.
	req2 := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req2.Extensions = &domain.ProtocolExtensions{SourceProtocol: "openai", Params: map[string]json.RawMessage{
		"dialect.enable_thinking": json.RawMessage(`true`),
	}}
	var top2 map[string]any
	require.NoError(t, json.Unmarshal(marshalChatBodyWithExtensions(context.Background(), "test", req2), &top2))
	assert.Equal(t, true, top2["enable_thinking"])
}

// Phase-2 format: output_config.format shares openai's response_format wire
// shape — the translation is a key rename; both subfields can coexist.
func TestOpenAICompatible_FormatTranslatedToResponseFormat(t *testing.T) {
	t.Parallel()
	req := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = &domain.ProtocolExtensions{
		SourceProtocol: "anthropic",
		Params: map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(
			`{"effort":"high","format":{"type":"json_schema","json_schema":{"name":"out","strict":true}}}`)},
	}
	var top map[string]any
	require.NoError(t, json.Unmarshal(marshalChatBodyWithExtensions(context.Background(), "test", req), &top))
	assert.Equal(t, "high", top["reasoning_effort"])
	rf, ok := top["response_format"].(map[string]any)
	require.True(t, ok, "response_format must be on the wire, got %v", top)
	assert.Equal(t, "json_schema", rf["type"])
	_, hasOC := top["output_config"]
	assert.False(t, hasOC, "raw output_config object must NOT leak onto the openai wire")
}

// Phase-2 §4 outbound half: the admission-whitelisted anthropic-beta header
// reaches the upstream (the envelope carry was dead without setBetaHeader).
func TestAnthropicBetaHeader_Forwarded(t *testing.T) {
	t.Parallel()
	var gotBeta string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBeta = r.Header.Get("anthropic-beta")
		anthropicOKBody(w)
	}))
	defer server.Close()

	p, err := NewAnthropicProvider("an", server.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	req := &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = &domain.ProtocolExtensions{
		SourceProtocol: "anthropic",
		Headers:        map[string]string{"anthropic-beta": "thinking-display-updates-2026-08-18"},
	}
	_, err = p.Chat(context.Background(), req, "k")
	require.NoError(t, err)
	assert.Equal(t, "thinking-display-updates-2026-08-18", gotBeta)

	// No envelope header → no outbound header.
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("anthropic-beta") != "" {
			t.Error("beta header must not be set without an envelope carry")
		}
		anthropicOKBody(w)
	}))
	defer server2.Close()
	p2, _ := NewAnthropicProvider("an2", server2.URL, "k", nil, 10*time.Second)
	req2 := &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	_, err = p2.Chat(context.Background(), req2, "k")
	require.NoError(t, err)
}

// reasoning.effort ≡ reasoning_effort: the inbound chain (admission → lift)
// lands on the openai wire as reasoning_effort. The Responses-style object
// itself must never reach an openai-protocol upstream.
func TestOpenAICompatible_ReasoningObjectLandsAsReasoningEffort(t *testing.T) {
	t.Parallel()
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c1", "object": "chat.completion", "model": "m",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "ok"},
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer server.Close()

	// "high" takes the shared-enum lane (also envelope-ized for anthropic
	// upstreams); "minimal" is openai-only and rides the lift key alone.
	for _, effort := range []string{"high", "minimal"} {
		body := []byte(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"` + effort + `"}}`)
		env, err := admission.Admit("openai", body, "")
		require.NoError(t, err)
		var req domain.OpenAIRequest
		require.NoError(t, json.Unmarshal(body, &req))
		req.Extensions = env
		admission.LiftReasoningEffort(&req, env)

		p := NewOpenAICompatible("oc", server.URL, 10*time.Second)
		_, err = p.Chat(context.Background(), &req, "k")
		require.NoError(t, err)

		assert.Equal(t, effort, got["reasoning_effort"], "effort %q: wire = %v", effort, got)
		_, hasReasoning := got["reasoning"]
		assert.False(t, hasReasoning, "reasoning object must not reach an openai-protocol upstream: %v", got)
		_, hasOutputConfig := got["output_config"]
		assert.False(t, hasOutputConfig, "anthropic output_config must not leak onto the openai wire: %v", got)
	}
}
