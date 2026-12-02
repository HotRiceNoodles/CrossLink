package guardrail

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An Anthropic thinking block keys its text as "thinking" — the counterpart of
// chat reasoning_content. It is text: the request extractor must inspect it
// rather than reporting the body as uninspectable (which strict coverage
// rejects), and a mask must rewrite that field.
func TestExtractContent_AnthropicThinkingIsText(t *testing.T) {
	t.Parallel()

	body := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"SECRET plan","signature":"sig"},{"type":"text","text":"answer"}]},{"role":"user","content":"go on"}]}`

	ex := ExtractContent([]byte(body), "/v1/messages")
	require.NotNil(t, ex, "checkable content expected")
	assert.Contains(t, ex.Text, "SECRET plan", "thinking text is part of the detection input")
	assert.False(t, ex.Uninspectable, "a thinking block is text, not media")

	i := strings.Index(ex.Text, "SECRET")
	require.GreaterOrEqual(t, i, 0)
	masked, ok := ex.ApplyMask([]Span{{Start: i, End: i + len("SECRET"), Replacement: "[MASKED]"}})
	require.True(t, ok, "mask must apply")
	assert.NotContains(t, string(masked), "SECRET", "masked body: %s", masked)

	var after struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(masked, &after))
	// The assistant turn (string content on the user turn is left as is).
	var blocks []map[string]any
	require.NoError(t, json.Unmarshal(after.Messages[1].Content, &blocks))
	thinking := blocks[0]
	assert.Equal(t, "thinking", thinking["type"])
	assert.Equal(t, "[MASKED] plan", thinking["thinking"])
	assert.Equal(t, "sig", thinking["signature"], "the signature rides along untouched")
	assert.NotContains(t, thinking, "text", "no stray text field is introduced")
}

// A redacted thinking block is an opaque blob: still not text-inspectable.
func TestExtractContent_AnthropicRedactedThinkingStaysUninspectable(t *testing.T) {
	t.Parallel()

	body := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`
	ex := ExtractContent([]byte(body), "/v1/messages")
	require.NotNil(t, ex)
	assert.True(t, ex.Uninspectable)
	assert.NotContains(t, ex.Text, "opaque")
}
