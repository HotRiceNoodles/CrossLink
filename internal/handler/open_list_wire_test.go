package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// End-to-end open inbound list (gateway adaptation plan §3/§4): a real handler
// over a real resolver, a REAL adapter and an httptest upstream that captures
// the wire — the same protocol forwards unmodeled fields verbatim, a cross
// protocol strips them and leaves an audit record on the usage row.

type wireCapture struct {
	mu      sync.Mutex
	body    map[string]json.RawMessage
	headers http.Header
	// makeProvider builds a fresh adapter for the harness (it registers one
	// instance per route).
	makeProvider func() provider.Provider
}

func (w *wireCapture) serve(okBody string) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var top map[string]json.RawMessage
		_ = json.Unmarshal(body, &top)
		w.mu.Lock()
		w.body, w.headers = top, r.Header.Clone()
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(okBody))
	}
}

func (w *wireCapture) last() (map[string]json.RawMessage, http.Header) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body, w.headers
}

const okOpenAIChat = `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

const okAnthropicMessage = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`

func openAIWire(t *testing.T) *wireCapture {
	t.Helper()
	w := &wireCapture{}
	srv := httptest.NewServer(w.serve(okOpenAIChat))
	t.Cleanup(srv.Close)
	w.makeProvider = func() provider.Provider {
		return provider.NewOpenAICompatible("oa", srv.URL, 10*time.Second)
	}
	return w
}

func anthropicWire(t *testing.T) *wireCapture {
	t.Helper()
	w := &wireCapture{}
	srv := httptest.NewServer(w.serve(okAnthropicMessage))
	t.Cleanup(srv.Close)
	w.makeProvider = func() provider.Provider {
		p, err := provider.NewAnthropicProvider("an", srv.URL, "k", nil, 10*time.Second)
		require.NoError(t, err)
		return p
	}
	return w
}

// The Claude Code case: an anthropic-inbound request carrying context_management
// and beta tokens reaches an anthropic-protocol upstream untouched.
func TestOpenList_AnthropicInboundToAnthropicUpstream(t *testing.T) {
	w := anthropicWire(t)
	hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
	body := `{"model":"glm-5","max_tokens":32,"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]},` +
		`"speed":"fast","future_flag":{"a":1},"messages":[{"role":"user","content":"hi"}]}`
	headers := map[string]string{"anthropic-beta": "context-management-2025-06-27, compact-2026-01-12 ,context-management-2025-06-27"}
	resp := hs.messages(t, headers, body, false, 0)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	got, hdr := w.last()
	assert.Equal(t, `{"edits":[{"type":"clear_tool_uses_20250919"}]}`, string(got["context_management"]), "unmodeled object must arrive verbatim")
	assert.Equal(t, `"fast"`, string(got["speed"]), "former reject-list scalar must arrive")
	assert.Equal(t, `{"a":1}`, string(got["future_flag"]))
	assert.Equal(t, "context-management-2025-06-27,compact-2026-01-12", hdr.Get("anthropic-beta"), "every beta token forwarded, deduped")
}

// Same request, openai-protocol upstream: the fields have no wire form there.
func TestOpenList_AnthropicInboundToOpenAIUpstream(t *testing.T) {
	w := openAIWire(t)
	hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
	body := `{"model":"glm-5","max_tokens":32,"context_management":{"edits":[]},"speed":"fast","messages":[{"role":"user","content":"hi"}]}`
	resp := hs.messages(t, map[string]string{"anthropic-beta": "compact-2026-01-12"}, body, false, 0)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	got, _ := w.last()
	assert.Nil(t, got["context_management"])
	assert.Nil(t, got["speed"])
	assert.Nil(t, got["output_config"])

	row := hs.usageRows(t)[0]
	attempts := string(row.Attempts)
	assert.Contains(t, attempts, `"param":"context_management"`)
	assert.Contains(t, attempts, `"param":"speed"`)
	assert.Contains(t, attempts, `"param":"anthropic-beta"`)
	assert.Contains(t, attempts, "cross_protocol_no_equivalent")
}

// An openai-inbound request's unmodeled fields reach an openai-protocol
// upstream verbatim — service_tier was on the reject list until the surfaces
// opened. web_search_options is not here: it is back on the deny list, see
// TestOpenList_ServerSideCapabilitiesAreRefused.
func TestOpenList_OpenAIInboundToOpenAIUpstream(t *testing.T) {
	w := openAIWire(t)
	hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
	body := `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],` +
		`"service_tier":"priority","future_flag":[1,{"a":2}],"reasoning_effort":"high"}`
	resp := hs.chat(t, nil, body, false, 0)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	got, _ := w.last()
	assert.Equal(t, `"priority"`, string(got["service_tier"]))
	assert.Equal(t, `[1,{"a":2}]`, string(got["future_flag"]))
	assert.Equal(t, `"high"`, string(got["reasoning_effort"]), "known field still serialized by the struct")
}

// The deny list is the gateway's own decision, taken before any upstream is
// involved: a server-side capability is refused with its reason on the surface
// that sends it, and nothing reaches the wire or the census.
func TestOpenList_ServerSideCapabilitiesAreRefused(t *testing.T) {
	for _, tc := range []struct{ name, path, body, param, reason string }{
		{
			"openai inbound: web_search_options", "/v1/chat/completions",
			`{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"web_search_options":{},"future_flag":1}`,
			"web_search_options", "it turns on the upstream's server-side web search",
		},
		{
			"anthropic inbound: mcp_servers", "/v1/messages",
			`{"model":"glm-5","max_tokens":32,"mcp_servers":[{"type":"url","url":"https://x","name":"s"}],"messages":[{"role":"user","content":"hi"}]}`,
			"mcp_servers", "it makes the upstream connect to servers named in the request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := &censusCollector{}
			upstream := &effortCapturingProvider{}
			rig := newCensusRig(t, collector, upstream)

			resp := rig.post(t, tc.path, tc.body, nil)
			require.Equal(t, http.StatusBadRequest, resp.Code, "body=%s", resp.Body.String())
			assert.Equal(t, fmt.Sprintf("parameter %q is not allowed on this gateway: %s; remove it from the request", tc.param, tc.reason),
				clientMessage(t, resp.Body.Bytes()), "the client is told which parameter and why")
			assert.Zero(t, upstream.calls, "a refused request must never reach the upstream")
			// The census counts what the gateway itself turned away: seen and refused,
			// never forwarded, so the operator can see the demand a deny-list entry faces.
			row := collector.rows()["param:"+tc.param]
			assert.Equal(t, int64(1), row.Seen, tc.param)
			assert.Equal(t, int64(1), row.Refused, tc.param)
			assert.Zero(t, row.Forwarded, tc.param)
			assert.Zero(t, row.Stripped, tc.param)
			assert.Len(t, collector.rows(), 1, "only the refused name is reported")
		})
	}
}

// Cross protocol the other way: openai-inbound unmodeled fields never reach an
// anthropic wire, with the audit record on the usage row.
func TestOpenList_OpenAIInboundToAnthropicUpstream(t *testing.T) {
	w := anthropicWire(t)
	hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
	body := `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"future_flag":{"a":1},"service_tier":"priority"}`
	resp := hs.chat(t, nil, body, false, 0)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	got, _ := w.last()
	assert.Nil(t, got["future_flag"])
	assert.Nil(t, got["service_tier"])
	attempts := string(hs.usageRows(t)[0].Attempts)
	assert.Contains(t, attempts, `"param":"future_flag"`)
	assert.Contains(t, attempts, "cross_protocol_no_equivalent")
	assert.False(t, strings.Contains(attempts, "anthropic-beta"), "no beta header was sent, none is audited")
}

// A cross-protocol hop drops the KNOWN params the upstream's wire has no form
// for. They are not unknown to the gateway, so they are not in the census;
// the attempt keeps an audit record instead, in the usage log.
func TestOpenList_CrossProtocolKnownParamsAreAudited(t *testing.T) {
	t.Run("anthropic inbound: top_k to an OpenAI upstream", func(t *testing.T) {
		w := openAIWire(t)
		hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
		resp := hs.messages(t, nil, `{"model":"glm-5","max_tokens":32,"top_k":40,"messages":[{"role":"user","content":"hi"}]}`, false, 0)
		require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())
		attempts := string(hs.usageRows(t)[0].Attempts)
		assert.Contains(t, attempts, `"param":"top_k"`)
		assert.Contains(t, attempts, "cross_protocol_no_equivalent")
		body, _ := w.last()
		assert.Nil(t, body["top_k"])
	})
	t.Run("openai inbound: generation params to an Anthropic upstream", func(t *testing.T) {
		w := anthropicWire(t)
		hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
		resp := hs.chat(t, nil, `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"frequency_penalty":0.5,"seed":7}`, false, 0)
		require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())
		attempts := string(hs.usageRows(t)[0].Attempts)
		assert.Contains(t, attempts, `"param":"frequency_penalty"`)
		assert.Contains(t, attempts, `"param":"seed"`)
	})
}

// A replayed conversation keeps the block types a user turn carries that the
// OpenAI shape has no room for — the server tool result that answers the
// assistant's server_tool_use, ahead of the tool results, as the client sent
// it. Before the carry the gateway dropped it and the upstream rejected the
// turn.
func TestOpenList_UserTurnBlocksReachAnthropicUpstream(t *testing.T) {
	w := anthropicWire(t)
	hs := newPlanHarnessWith(t, w.makeProvider(), w.makeProvider())
	const turn = `[{"role":"assistant","content":[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{"query":"q"}}]},` +
		`{"role":"user","content":[{"type":"web_search_tool_result","tool_use_id":"srv1","content":[{"type":"web_search_result","url":"https://x","title":"t","encrypted_content":"enc","page_age":"p"}]},` +
		`{"type":"tool_result","tool_use_id":"t1","content":"r1"}]}]`
	resp := hs.messages(t, nil, `{"model":"glm-5","max_tokens":32,"messages":`+turn+`}`, false, 0)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	body, _ := w.last()
	assert.JSONEq(t, turn, string(body["messages"]), "the turns arrive as the client sent them")
}
