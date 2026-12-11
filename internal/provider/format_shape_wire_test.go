package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Structured outputs on the two cross-protocol lanes. The shapes differ —
// openai nests the schema under json_schema (with a required name), Anthropic
// carries it flat — so each upstream must receive its own protocol's shape,
// never the other's.

const citySchema = `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`

// anthropic-inbound → openai-protocol upstream: flat format becomes openai's
// nested json_schema on the wire.
func TestOpenAICompatible_UpstreamReceivesNestedResponseFormat(t *testing.T) {
	t.Parallel()

	req := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = &domain.ProtocolExtensions{
		SourceProtocol: "anthropic",
		Params: map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(
			`{"effort":"high","format":{"type":"json_schema","schema":` + citySchema + `}}`)},
	}
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(marshalChatBodyWithExtensions(context.Background(), "test", req), &top))
	assert.JSONEq(t, `{"type":"json_schema","json_schema":{"name":"response","schema":`+citySchema+`}}`, string(top["response_format"]))
	assert.Equal(t, `"high"`, string(top["reasoning_effort"]))
	_, hasOC := top["output_config"]
	assert.False(t, hasOC, "the anthropic field never leaks onto the openai wire")
}

// openai-inbound → openai-protocol upstream: the client's own shape is forwarded
// untouched (the envelope copy is never re-wrapped).
func TestOpenAICompatible_SameProtocolResponseFormatUntouched(t *testing.T) {
	t.Parallel()

	nested := `{"type":"json_schema","json_schema":{"name":"out","strict":true,"schema":` + citySchema + `}}`
	req := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	req.Extensions = &domain.ProtocolExtensions{
		SourceProtocol: "openai",
		Params:         map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"format":` + nested + `}`)},
	}
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(marshalChatBodyWithExtensions(context.Background(), "test", req), &top))
	assert.JSONEq(t, nested, string(top["response_format"]))
}

// openai-inbound → anthropic-protocol upstream: nested becomes flat; json_object
// (which Anthropic cannot express) is dropped while the effort still rides.
func TestAnthropicUpstream_ReceivesFlatOutputConfigFormat(t *testing.T) {
	t.Parallel()

	var gotBody map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(raw)
		_ = json.Unmarshal(raw, &gotBody)
		anthropicOKBody(w)
	}))
	defer server.Close()

	p, err := NewAnthropicProvider("an", server.URL, "k", []byte(`{"api_version":"2026-10-21"}`), 10*time.Second)
	require.NoError(t, err)
	run := func(format string) {
		req := &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
		req.Extensions = &domain.ProtocolExtensions{
			SourceProtocol: "openai",
			Params:         map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high","format":` + format + `}`)},
		}
		_, err := p.Chat(context.Background(), req, "k")
		require.NoError(t, err)
	}

	run(`{"type":"json_schema","json_schema":{"name":"out","strict":true,"schema":` + citySchema + `}}`)
	require.NotNil(t, gotBody["output_config"], "outbound body must carry output_config, got %v", gotBody)
	assert.JSONEq(t, `{"effort":"high","format":{"type":"json_schema","schema":`+citySchema+`}}`, string(gotBody["output_config"]))

	run(`{"type":"json_object"}`)
	assert.JSONEq(t, `{"effort":"high"}`, string(gotBody["output_config"]), "json_object is dropped, not forwarded to a certain 400")
}
