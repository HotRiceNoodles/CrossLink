package handler

// output_config is forwarded and the upstream adjudicates (operator decision
// 2026-12-10): no api_version gate, no enum check, no gateway 400. Real
// admission middleware, real handler, real adapter, local upstream. The tests
// share the plan-pool harness, which swaps a process-wide runtime, so they
// run sequentially.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/unknownparams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Claude Code sends effort and a task budget together; neither is judged here.
const claudeCodeOutputConfig = `{"model":"glm-5","max_tokens":32,"output_config":{"effort":"high","task_budget":{"total":64000}},"messages":[{"role":"user","content":"hi"}]}`

// captureWire is a wireCapture over a server that answers every request with
// one fixed reply, JSON or SSE.
func captureWire(t *testing.T, contentType, reply string, newProvider func(*testing.T, string) provider.Provider) *wireCapture {
	t.Helper()
	w := &wireCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var top map[string]json.RawMessage
		_ = json.Unmarshal(body, &top)
		w.mu.Lock()
		w.body, w.headers = top, r.Header.Clone()
		w.mu.Unlock()
		rw.Header().Set("Content-Type", contentType)
		_, _ = rw.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	w.makeProvider = func() provider.Provider { return newProvider(t, srv.URL) }
	return w
}

// streaming turns the fixed request bodies into stream requests.
func streaming(body string) string {
	return strings.Replace(body, `"max_tokens":32,`, `"max_tokens":32,"stream":true,`, 1)
}

// anthropicRejection builds an Anthropic-style error body around a message.
func anthropicRejection(message string) string {
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "invalid_request_error", "message": message},
	})
	return string(body)
}

// clientMessage reads the Anthropic error envelope's message.
func clientMessage(t *testing.T, body []byte) string {
	t.Helper()
	var got struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &got), "body=%s", body)
	return got.Error.Message
}

// A legacy-version upstream (the adapter's default, 2023-06-01) receives the
// client's output_config whole: effort, and the task budget the gateway does
// not model, nested back where the client put it.
func TestOutputConfig_ForwardedWhateverTheVersion(t *testing.T) {
	for _, tc := range []struct{ name, body, replyType, reply string }{
		{"non-stream", claudeCodeOutputConfig, "application/json", okAnthropicMessage},
		{"stream", streaming(claudeCodeOutputConfig), "text/event-stream", censusAnthropicSSE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := &censusCollector{}
			w := captureWire(t, tc.replyType, tc.reply, anthropicUpstream)
			rig := newCensusRig(t, collector, w.makeProvider())
			resp := rig.post(t, "/v1/messages", tc.body, nil)
			require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

			got, _ := w.last()
			assert.JSONEq(t, `{"effort":"high","task_budget":{"total":64000}}`, string(got["output_config"]))
			row := collector.rows()["param:output_config.task_budget"]
			assert.Equal(t, int64(1), row.Seen, "the unmodeled subfield is in the census under its dotted name")
			assert.Equal(t, int64(1), row.Forwarded)
			assert.Zero(t, row.Stripped)
		})
	}
}

// A third-party endpoint rejects output_config in its own words. Claude Code
// only retries without effort when the 400 names output_config.effort
// alongside "Extra inputs are not permitted", so the gateway lends the
// message that form and keeps the upstream's wording after it. The effort
// value is the upstream's call too: one outside the enum is forwarded.
func TestOutputConfig_RejectionNormalizedForClaudeCode(t *testing.T) {
	const wording = `unsupported parameter "output_config"`
	rejecting := fixedUpstream(t, http.StatusBadRequest, "application/json",
		anthropicRejection(wording), anthropicUpstream)

	for _, tc := range []struct{ name, body string }{
		{"effort in the enum", claudeCodeOutputConfig},
		{"effort outside the enum", strings.Replace(claudeCodeOutputConfig, `"effort":"high"`, `"effort":"ultra"`, 1)},
		{"streaming", streaming(claudeCodeOutputConfig)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := &censusCollector{}
			rig := newCensusRig(t, collector, rejecting)
			resp := rig.post(t, "/v1/messages", tc.body, nil)
			require.Equal(t, http.StatusBadRequest, resp.Code, "body=%s", resp.Body.String())
			assert.Equal(t, "output_config.effort: Extra inputs are not permitted. Upstream response: "+wording,
				clientMessage(t, resp.Body.Bytes()))

			// A rejection that names no raw subfield counts against every
			// forwarded one of the request.
			row := collector.rows()["param:output_config.task_budget"]
			assert.Equal(t, int64(1), row.Forwarded)
			assert.Equal(t, int64(1), row.Rejected)
			// The rejection names the upstream, so the operator knows which one
			// does not take the field: here the harness's "an" provider.
			assert.Equal(t, []unknownparams.Rejection{{Provider: "an", Model: "glm-5", Count: 1}}, row.RejectedBy)
		})
	}
}

// A message that names another subfield is the upstream's own: Claude Code has
// no retry for the task budget, and blaming effort would only cost a round trip.
func TestOutputConfig_RejectionOfAnotherSubfieldIsNotBlamedOnEffort(t *testing.T) {
	const wording = `output_config.task_budget: Extra inputs are not permitted`
	rejecting := fixedUpstream(t, http.StatusBadRequest, "application/json",
		anthropicRejection(wording), anthropicUpstream)
	collector := &censusCollector{}
	rig := newCensusRig(t, collector, rejecting)

	resp := rig.post(t, "/v1/messages", claudeCodeOutputConfig, nil)
	require.Equal(t, http.StatusBadRequest, resp.Code, "body=%s", resp.Body.String())
	assert.Equal(t, wording, clientMessage(t, resp.Body.Bytes()), "passes through as the upstream wrote it")

	row := collector.rows()["param:output_config.task_budget"]
	assert.Equal(t, int64(1), row.Rejected, "the subfield the message names is the one counted")
}

// Across protocols the modeled subfield translates and the rest is stripped
// with an audit record — and counted as stripped in the census.
func TestOutputConfig_CrossProtocolToOpenAIUpstream(t *testing.T) {
	collector := &censusCollector{}
	w := openAIWire(t)
	rig := newCensusRig(t, collector, w.makeProvider())
	resp := rig.post(t, "/v1/messages", claudeCodeOutputConfig, nil)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	got, _ := w.last()
	assert.Equal(t, `"high"`, string(got["reasoning_effort"]), "effort translates")
	assert.Nil(t, got["output_config"], "the task budget has no OpenAI form")
	attempts := string(rig.hs.usageRows(t)[0].Attempts)
	assert.Contains(t, attempts, `"param":"output_config.task_budget"`)
	assert.Contains(t, attempts, "cross_protocol_no_equivalent")
	row := collector.rows()["param:output_config.task_budget"]
	assert.Equal(t, int64(1), row.Stripped)
}

// The same normalization when the upstream names the field effort became on
// the OpenAI wire.
func TestOutputConfig_CrossProtocolRejectionNormalizedForClaudeCode(t *testing.T) {
	const wording = "Unrecognized request argument: reasoning_effort"
	rejecting := fixedUpstream(t, http.StatusBadRequest, "application/json",
		anthropicRejection(wording), openAIUpstream)
	collector := &censusCollector{}
	rig := newCensusRig(t, collector, rejecting)

	resp := rig.post(t, "/v1/messages", claudeCodeOutputConfig, nil)
	require.Equal(t, http.StatusBadRequest, resp.Code, "body=%s", resp.Body.String())
	assert.Equal(t, "output_config.effort: Extra inputs are not permitted. Upstream response: "+wording,
		clientMessage(t, resp.Body.Bytes()))
}
