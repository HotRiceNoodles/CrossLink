package translator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// User-turn block types the OpenAI shape has no room for — a server tool
// result, a search_result citation, a container upload — ride the internal
// message and come back verbatim for a same-protocol upstream. Before this
// carry the forward pass dropped them: a replayed conversation lost its
// server tool results, and the upstream rejects the turn that answers a
// server_tool_use without one.

const (
	serverToolResult = `{"type":"web_search_tool_result","tool_use_id":"srv1","content":` +
		`{"type":"web_search_result","url":"https://x","title":"t","encrypted_content":"enc","page_age":"p"}}`
	plainToolResult = `{"type":"tool_result","tool_use_id":"t1","content":"r1"}`
	serverToolUse   = `{"type":"server_tool_use","id":"srv1","name":"web_search","input":{"query":"q"}}`
	searchResult    = `{"type":"search_result","source":"web_search_result","title":"t","url":"https://x","encrypted_content":"enc"}`
)

// roundTripMessages runs anthropic-inbound messages through the internal
// representation and back to an Anthropic request, and returns the rebuilt
// messages marshaled.
func roundTripMessages(t *testing.T, messages string) []string {
	t.Helper()
	var req domain.AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","max_tokens":32,"messages":`+messages+`}`), &req))
	internal, err := AnthropicToOpenAI(&req, "")
	require.NoError(t, err)
	back, err := OpenAIToAnthropicRequest(internal)
	require.NoError(t, err)
	out := make([]string, 0, len(back.Messages))
	for _, m := range back.Messages {
		out = append(out, string(m.Content))
	}
	return out
}

// types lists the "type" of every block of a message content, in wire order.
func types(t *testing.T, content string) []string {
	t.Helper()
	if !strings.HasPrefix(content, "[") {
		return []string{"(string)"}
	}
	var blocks []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(content), &blocks))
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		var typ string
		require.NoError(t, json.Unmarshal(b["type"], &typ))
		out = append(out, typ)
	}
	return out
}

func TestUserTurn_ServerToolResultSurvivesRoundTrip(t *testing.T) {
	t.Parallel()
	got := roundTripMessages(t, `[{"role":"assistant","content":[`+serverToolUse+`]},`+
		`{"role":"user","content":[`+serverToolResult+`,`+plainToolResult+`]}]`)
	require.Len(t, got, 2)
	assert.JSONEq(t, `[`+serverToolUse+`]`, got[0], "the assistant's server_tool_use rides back too")
	assert.JSONEq(t, `[`+serverToolResult+`,`+plainToolResult+`]`, got[1],
		"the server tool result opens the turn, ahead of the tool_result, as the client sent it")
	assert.Contains(t, got[1], `"encrypted_content":"enc"`, "the opaque payload is intact")
}

func TestUserTurn_ServerToolResultWithText(t *testing.T) {
	t.Parallel()
	// Tool results stay ahead of trailing user text (preserving OpenAI
	// assistant(tool_calls) → tool adjacency); the carried block rides the
	// first emitted message alongside the tool_result.
	got := roundTripMessages(t, `[{"role":"user","content":[`+serverToolResult+`,`+plainToolResult+`,{"type":"text","text":"thanks"}]}]`)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"web_search_tool_result", "tool_result"}, types(t, got[0]))
	assert.Equal(t, []string{"(string)"}, types(t, got[1]))
	assert.Equal(t, `"thanks"`, got[1])
}

func TestUserTurn_SearchResultCitationSurvivesRoundTrip(t *testing.T) {
	t.Parallel()
	got := roundTripMessages(t, `[{"role":"user","content":[{"type":"text","text":"answer"},`+searchResult+`]}]`)
	require.Len(t, got, 1)
	assert.Equal(t, []string{"search_result", "text"}, types(t, got[0]))
	var blocks []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got[0]), &blocks))
	assert.JSONEq(t, searchResult, string(mustJSON(t, blocks[0])))
	assert.JSONEq(t, `{"type":"text","text":"answer"}`, string(mustJSON(t, blocks[1])))
}

func TestUserTurn_StringContentBecomesABlockArrayWithCarriedBlocks(t *testing.T) {
	t.Parallel()
	const upload = `{"type":"container_upload","container_id":"c1","content":[{"type":"text","text":"file"}]}`
	got := roundTripMessages(t, `[{"role":"user","content":[`+upload+`,{"type":"text","text":"hi"}]}]`)
	require.Len(t, got, 1)
	assert.Equal(t, []string{"container_upload", "text"}, types(t, got[0]), "a plain string cannot carry the block: the content becomes an array")
}

// The carry is for same-protocol replay only: nothing of it reaches an
// OpenAI-protocol wire, and a document or a prompt-cache marker in the same
// turn keeps its own handling.
func TestUserTurn_CarryStaysOffOpenAIWireAndLeavesOtherCarriesAlone(t *testing.T) {
	t.Parallel()
	var req domain.AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","max_tokens":32,"messages":[{"role":"user","content":[`+searchResult+`,`+
		`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"DATA"},"title":"spec"},`+
		`{"type":"text","text":"see attached","cache_control":{"type":"ephemeral"}}]}]}`), &req))
	internal, err := AnthropicToOpenAI(&req, "")
	require.NoError(t, err)

	wire, err := json.Marshal(internal.Messages)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), "search_result")
	assert.NotContains(t, string(wire), "UnknownBlocks")

	back, err := OpenAIToAnthropicRequest(internal)
	require.NoError(t, err)
	content := string(back.Messages[0].Content)
	assert.Equal(t, []string{"search_result", "text", "document"}, types(t, content))
	assert.Contains(t, content, `"cache_control":{"type":"ephemeral"}`, "the marker still lands on the rebuilt text block")
	assert.Contains(t, content, `"title":"spec"`, "the document is still re-emitted as sent")
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}
