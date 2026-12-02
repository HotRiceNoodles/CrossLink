package middleware

import (
	"strings"
	"testing"
)

// The response-cache guardrail re-check extracts the checkable text of a cached
// body. An Anthropic thinking block keys its text as "thinking", not "text".
func TestExtractCachedResponseText_IncludesThinking(t *testing.T) {
	t.Parallel()

	body := `{"content":[{"type":"thinking","thinking":"the plan","signature":"sig"},{"type":"text","text":"the answer"},` +
		`{"type":"tool_use","id":"t1","name":"f","input":{"a":1}}]}`
	got := extractCachedResponseText([]byte(body), "/v1/messages")
	for _, want := range []string{"the plan", "the answer", `{"a":1}`} {
		if !strings.Contains(got, want) {
			t.Errorf("checkable text %q missing from %q", want, got)
		}
	}
}
