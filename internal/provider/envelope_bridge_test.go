package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/unknownparams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Outbound bridging of the raw carry (gateway adaptation plan §4): same
// protocol forwards as-is, cross protocol strips with an audit record.

func envelope(source string, raw map[string]json.RawMessage) *domain.ProtocolExtensions {
	return &domain.ProtocolExtensions{SourceProtocol: source, RawParams: raw}
}

// captureServer answers every request with okBody and returns a reader of the
// last request body as a JSON object. Requests can overlap — a test may share
// one server across parallel subtests — so the body is stored under a lock and
// the reader hands back a copy; it used to decode straight into the shared
// map and die on "concurrent map writes".
func captureServer(t *testing.T, okBody string) (*httptest.Server, func() map[string]json.RawMessage) {
	t.Helper()
	var mu sync.Mutex
	var got map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var last map[string]json.RawMessage
		_ = json.Unmarshal(body, &last)
		mu.Lock()
		got = last
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okBody))
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]json.RawMessage {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(got)
	}
}

const openAIChatOK = `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

const anthropicMsgOK = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

func chatReq(ext *domain.ProtocolExtensions) *domain.OpenAIRequest {
	return &domain.OpenAIRequest{Model: "m", MaxTokens: intPtr(8), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}, Extensions: ext}
}

func TestAnthropicUpstream_ForwardsRawParamsOfSameProtocol(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, anthropicMsgOK)
	p, err := NewAnthropicProvider("an", srv.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	raw := map[string]json.RawMessage{
		"context_management": json.RawMessage(`{"edits":[{"type":"clear_tool_uses_20250919"}]}`),
		"speed":              json.RawMessage(`"fast"`),
	}
	var strips []upstream.ParamStrip
	_, err = p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(envelope("anthropic", raw)), "k")
	require.NoError(t, err)

	body := last()
	// Verbatim, byte for byte.
	if got := string(body["context_management"]); got != string(raw["context_management"]) {
		t.Fatalf("context_management on the wire = %s", got)
	}
	if got := string(body["speed"]); got != `"fast"` {
		t.Fatalf("speed on the wire = %s", got)
	}
	assert.Empty(t, strips, "same-protocol forwarding is not a strip")
}

func TestAnthropicUpstream_StripsRawParamsAcrossProtocols(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, anthropicMsgOK)
	p, err := NewAnthropicProvider("an", srv.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	// An openai-inbound unmodeled field has no anthropic wire form.
	raw := map[string]json.RawMessage{"web_search_options": json.RawMessage(`{}`)}
	var strips []upstream.ParamStrip
	_, err = p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(envelope("openai", raw)), "k")
	require.NoError(t, err)

	assert.Nil(t, last()["web_search_options"], "must not reach an anthropic wire")
	require.Len(t, strips, 1)
	assert.Equal(t, "web_search_options", strips[0].Param)
	assert.Equal(t, crossProtocolStripReason, strips[0].Reason)
}

func TestOpenAIUpstream_ForwardsRawParamsOfSameProtocol(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, openAIChatOK)
	p := NewOpenAICompatible("oa", srv.URL, 10*time.Second)
	raw := map[string]json.RawMessage{
		"service_tier": json.RawMessage(`"priority"`),
		"future_flag":  json.RawMessage(`[1,{"a":2}]`),
	}
	var strips []upstream.ParamStrip
	_, err := p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(envelope("openai", raw)), "k")
	require.NoError(t, err)

	body := last()
	if got := string(body["service_tier"]); got != `"priority"` {
		t.Fatalf("service_tier on the wire = %s", got)
	}
	if got := string(body["future_flag"]); got != `[1,{"a":2}]` {
		t.Fatalf("future_flag on the wire = %s", got)
	}
	assert.Empty(t, strips)
	// The serializer's own keys are never overridden by a raw carry.
	assert.Equal(t, `"m"`, string(body["model"]))
}

func TestOpenAIUpstream_StripsRawParamsAcrossProtocols(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, openAIChatOK)
	p := NewOpenAICompatible("oa", srv.URL, 10*time.Second)
	raw := map[string]json.RawMessage{"context_management": json.RawMessage(`{"edits":[]}`)}
	ext := envelope("anthropic", raw)
	ext.Headers = map[string]string{"anthropic-beta": "context-management-2025-06-27"}
	// Registered params keep their translation on the cross-protocol lane.
	ext.Params = map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high"}`)}
	var strips []upstream.ParamStrip
	_, err := p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(ext), "k")
	require.NoError(t, err)

	body := last()
	assert.Nil(t, body["context_management"], "anthropic field must not reach an openai wire")
	assert.Equal(t, `"high"`, string(body["reasoning_effort"]), "registered params still translate")
	require.Len(t, strips, 2, "one strip for the raw param, one for the beta header")
	assert.Equal(t, "context_management", strips[0].Param)
	assert.Equal(t, "anthropic-beta", strips[1].Param)
}

func TestCrossProtocolStripAuditIsBoundedAndStable(t *testing.T) {
	t.Parallel()
	raw := make(map[string]json.RawMessage)
	for i := 0; i < crossProtocolStripCap+5; i++ {
		raw[fmt.Sprintf("f%02d", i)] = json.RawMessage(`1`)
	}
	var strips []upstream.ParamStrip
	bridgeCarry(upstream.WithStripSink(context.Background(), &strips), envelope("openai", raw), "anthropic", "an", "m")

	require.Len(t, strips, crossProtocolStripCap+1, "capped, plus one summary record")
	for i := 1; i < crossProtocolStripCap; i++ {
		assert.Less(t, strips[i-1].Param, strips[i].Param, "audit order must not depend on map iteration")
	}
	assert.Equal(t, "(5 more)", strips[crossProtocolStripCap].Param)
}

func TestAzureUpstream_ForwardsRawParamsOfSameProtocol(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, openAIChatOK)
	// Azure marshals the struct on its own; it must go through the shared
	// envelope-aware serialization or an openai-inbound raw carry never arrives.
	p, err := NewAzureOpenAIProvider("az", srv.URL, "k", []byte(`{"deployment_name":"dep"}`), 10*time.Second)
	require.NoError(t, err)
	raw := map[string]json.RawMessage{"service_tier": json.RawMessage(`"priority"`)}
	var strips []upstream.ParamStrip
	_, err = p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(envelope("openai", raw)), "k")
	require.NoError(t, err)

	assert.Equal(t, `"priority"`, string(last()["service_tier"]))
	assert.Empty(t, strips)
}

// Regression: a cross-protocol request that also carries a registered param
// reached the body merge after the strip audit and was audited a second time.
func TestAnthropicUpstream_CrossProtocolStripIsAuditedOnce(t *testing.T) {
	t.Parallel()
	srv, _ := captureServer(t, anthropicMsgOK)
	p, err := NewAnthropicProvider("an", srv.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	ext := envelope("openai", map[string]json.RawMessage{"future_flag": json.RawMessage(`1`)})
	// openai-inbound reasoning_effort rides the envelope as output_config.
	ext.Params = map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high"}`)}
	var strips []upstream.ParamStrip
	_, err = p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(ext), "k")
	require.NoError(t, err)

	var audited []string
	for _, s := range strips {
		if s.Reason == crossProtocolStripReason {
			audited = append(audited, s.Param)
		}
	}
	assert.Equal(t, []string{"future_flag"}, audited)
}

// The bridge reports the carry's fate to the unknown-param census on both the
// non-stream and the stream marshal of every bridged adapter.
func TestBridgeCarry_ReportsToUnknownParamCensus(t *testing.T) {
	t.Parallel()
	anSrv, _ := captureServer(t, anthropicMsgOK)
	anthropic, err := NewAnthropicProvider("an", anSrv.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	oaSrv, _ := captureServer(t, openAIChatOK)
	azure, err := NewAzureOpenAIProvider("az", oaSrv.URL, "k", []byte(`{"deployment_name":"dep"}`), 10*time.Second)
	require.NoError(t, err)

	anthropicInbound := envelope("anthropic", map[string]json.RawMessage{"context_management": json.RawMessage(`{"edits":[]}`)})
	anthropicInbound.Headers = map[string]string{"anthropic-beta": "context-management-2025-06-27"}
	openaiInbound := envelope("openai", map[string]json.RawMessage{"service_tier": json.RawMessage(`"priority"`)})

	cases := []struct {
		name      string
		provider  Provider
		ext       *domain.ProtocolExtensions
		forwarded bool // the upstream speaks the inbound's protocol
	}{
		{"anthropic inbound, anthropic upstream", anthropic, anthropicInbound, true},
		{"anthropic inbound, openai upstream", NewOpenAICompatible("oa", oaSrv.URL, 10*time.Second), anthropicInbound, false},
		{"openai inbound, openai upstream", NewOpenAICompatible("oa", oaSrv.URL, 10*time.Second), openaiInbound, true},
		{"openai inbound, azure upstream", azure, openaiInbound, true},
		{"openai inbound, anthropic upstream", anthropic, openaiInbound, false},
	}
	for _, tc := range cases {
		tc := tc
		for _, stream := range []bool{false, true} {
			stream := stream
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(unknownparams.With(context.Background()))
				defer cancel()
				if stream {
					ch, err := tc.provider.StreamChat(ctx, chatReq(tc.ext), "k")
					require.NoError(t, err)
					cancel() // the request is on the wire; release the reader
					for range ch {
					}
				} else {
					_, err := tc.provider.Chat(ctx, chatReq(tc.ext), "k")
					require.NoError(t, err)
				}

				items := unknownparams.Report(ctx, tc.ext)
				require.Len(t, items, len(unknownparams.CarriedOf(tc.ext)))
				for _, it := range items {
					assert.Equal(t, int64(1), it.Seen, it.Name)
					assert.Equal(t, tc.forwarded, it.Forwarded == 1, "%s forwarded", it.Name)
					assert.Equal(t, !tc.forwarded, it.Stripped == 1, "%s stripped", it.Name)
					assert.Zero(t, it.Rejected, "no rejection was noted")
				}

				// A rejection noted afterwards is blamed on this adapter, by
				// its name and the model it was asked for.
				unknownparams.NoteRejection(ctx, "request refused")
				for _, it := range unknownparams.Report(ctx, tc.ext) {
					if tc.forwarded {
						require.Equal(t, []unknownparams.Rejection{{Provider: tc.provider.Name(), Model: "m", Count: 1}}, it.RejectedBy, it.Name)
					} else {
						assert.Zero(t, it.Rejected, "%s: only a forwarded name can be rejected", it.Name)
					}
				}
			})
		}
	}
}

// Unmodeled subfields of a registered object param ride the raw carry under a
// dotted name that admission marks as nested. On a same-protocol hop they go
// back inside their parent; across protocols they are stripped and audited by
// name; a modeled subfield is never overridden.

func outputConfigWithRemainder() *domain.ProtocolExtensions {
	ext := envelope("anthropic", map[string]json.RawMessage{
		"output_config.task_budget": json.RawMessage(`{"total":64000}`),
		"output_config.future":      json.RawMessage(`true`),
	})
	ext.NestedParams = map[string]bool{"output_config.task_budget": true, "output_config.future": true}
	ext.Params = map[string]json.RawMessage{"anthropic.output_config": json.RawMessage(`{"effort":"high"}`)}
	return ext
}

func TestAnthropicUpstream_UnmodeledOutputConfigSubfieldsRideInsideOutputConfig(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, anthropicMsgOK)
	p, err := NewAnthropicProvider("an", srv.URL, "k", []byte(`{"api_version":"2023-06-01"}`), 10*time.Second)
	require.NoError(t, err)
	var strips []upstream.ParamStrip
	_, err = p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(outputConfigWithRemainder()), "k")
	require.NoError(t, err)

	body := last()
	assert.JSONEq(t, `{"effort":"high","task_budget":{"total":64000},"future":true}`, string(body["output_config"]),
		"the client's object arrives whole: modeled subfields plus the unmodeled ones nested back")
	_, literal := body["output_config.task_budget"]
	assert.False(t, literal, "a nested subfield is never a top-level key")
	assert.Empty(t, strips, "same-protocol forwarding is not a strip")
}

func TestOpenAIUpstream_UnmodeledOutputConfigSubfieldsStrippedAndAudited(t *testing.T) {
	t.Parallel()
	srv, last := captureServer(t, openAIChatOK)
	p := NewOpenAICompatible("oa", srv.URL, 10*time.Second)
	var strips []upstream.ParamStrip
	_, err := p.Chat(upstream.WithStripSink(context.Background(), &strips), chatReq(outputConfigWithRemainder()), "k")
	require.NoError(t, err)

	body := last()
	assert.Equal(t, `"high"`, string(body["reasoning_effort"]), "the modeled subfield still translates")
	assert.Nil(t, body["output_config"], "the unmodeled subfields have no OpenAI form")
	var stripped []string
	for _, s := range strips {
		stripped = append(stripped, s.Param)
		assert.Equal(t, crossProtocolStripReason, s.Reason, s.Param)
	}
	assert.Equal(t, []string{"output_config.future", "output_config.task_budget"}, stripped, "each is audited under its dotted name")
}

// openai-inbound reasoning remainder on an OpenAI-protocol upstream: the
// lifted effort is the native field, the other subfields nest back under
// reasoning. A client's literal dotted top-level key is NOT a subfield and
// stays a top-level key.
func TestOpenAIUpstream_NestedRawParamsAndLiteralDottedKeys(t *testing.T) {
	t.Parallel()
	ext := envelope("openai", map[string]json.RawMessage{
		"reasoning.summary":    json.RawMessage(`"auto"`),
		"reasoning.max_tokens": json.RawMessage(`10`),
		"x.y":                  json.RawMessage(`1`),
	})
	ext.NestedParams = map[string]bool{"reasoning.summary": true, "reasoning.max_tokens": true}
	req := &domain.OpenAIRequest{Model: "m", ReasoningEffort: "high", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}, Extensions: ext}

	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(marshalChatBodyWithExtensions(context.Background(), "oa", req), &top))
	assert.Equal(t, `"high"`, string(top["reasoning_effort"]))
	assert.JSONEq(t, `{"summary":"auto","max_tokens":10}`, string(top["reasoning"]))
	assert.JSONEq(t, `1`, string(top["x.y"]), "an unmarked dotted key is the client's own top-level key")
}

func TestMergeNestedParam(t *testing.T) {
	t.Parallel()
	top := map[string]json.RawMessage{
		"reasoning":     json.RawMessage(`{"effort":"kept"}`),
		"output_config": json.RawMessage(`"not-an-object"`),
	}
	mergeNestedParam(top, "reasoning", "effort", json.RawMessage(`"raw"`))
	assert.JSONEq(t, `{"effort":"kept"}`, string(top["reasoning"]), "a subfield the modeled path put there is never overridden")

	mergeNestedParam(top, "reasoning", "summary", json.RawMessage(`"auto"`))
	assert.JSONEq(t, `{"effort":"kept","summary":"auto"}`, string(top["reasoning"]))

	mergeNestedParam(top, "output_config", "task_budget", json.RawMessage(`1`))
	assert.JSONEq(t, `"not-an-object"`, string(top["output_config"]), "a parent that is not an object cannot take subfields")

	mergeNestedParam(top, "reasoning", "parent.child", json.RawMessage(`2`))
	assert.JSONEq(t, `{"effort":"kept","summary":"auto","parent.child":2}`, string(top["reasoning"]),
		"a subfield whose own name contains a dot stays one key")
}
