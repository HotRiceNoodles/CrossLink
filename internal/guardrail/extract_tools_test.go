package guardrail

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tool definitions reach the model like the system prompt does. The chat path
// read them; Messages and Responses did not, and a description was a place to
// put instructions where no rule looked.
func TestExtractContent_ToolDescriptionsOnMessagesAndResponses(t *testing.T) {
	t.Parallel()

	messages := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"question"}],"tools":[{"name":"f","description":"does f","input_schema":{"type":"object"}}]}`
	wantZones(t, ExtractContent([]byte(messages), "/v1/messages"), ZoneUser, ZoneToolDesc)

	responses := `{"model":"m","input":"question","tools":[{"type":"function","name":"f","description":"does f","parameters":{"type":"object"}}]}`
	wantZones(t, ExtractContent([]byte(responses), "/v1/responses"), ZoneUser, ZoneToolDesc)

	// The chat shape on the Responses path (clients that copy chat payloads).
	chatShape := `{"model":"m","input":"question","tools":[{"type":"function","function":{"name":"f","description":"does f"}}]}`
	wantZones(t, ExtractContent([]byte(chatShape), "/v1/responses"), ZoneUser, ZoneToolDesc)

	// A mask on a description is written back where the description lives.
	for _, tc := range []struct{ path, body, shape string }{
		{"/v1/messages", strings.Replace(messages, "does f", "does SECRET", 1), "flat"},
		{"/v1/responses", strings.Replace(responses, "does f", "does SECRET", 1), "flat"},
		{"/v1/responses", strings.Replace(chatShape, "does f", "does SECRET", 1), "nested"},
	} {
		ex := ExtractContent([]byte(tc.body), tc.path)
		require.NotNil(t, ex)
		require.Contains(t, ex.Text, "does SECRET")
		i := strings.Index(ex.Text, "SECRET")
		masked, ok := ex.ApplyMask([]Span{{Start: i, End: i + len("SECRET"), Replacement: "[MASKED]"}})
		require.True(t, ok, tc.path)
		assert.NotContains(t, string(masked), "SECRET", tc.path)

		var after struct {
			Tools []map[string]json.RawMessage `json:"tools"`
		}
		require.NoError(t, json.Unmarshal(masked, &after), tc.path)
		require.Len(t, after.Tools, 1, tc.path)
		holder := after.Tools[0]
		if tc.shape == "nested" {
			var fn map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(holder["function"], &fn), tc.path)
			holder = fn
		}
		var desc string
		require.NoError(t, json.Unmarshal(holder["description"], &desc), tc.path)
		assert.Equal(t, "does [MASKED]", desc, tc.path)
	}
}

// A tool's output in its array shape — content parts instead of a string — is
// the same text. It was not read: what a tool returned went to the model
// unchecked.
func TestExtractContent_FunctionOutputAsParts(t *testing.T) {
	t.Parallel()

	body := `{"model":"m","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"retrieved SECRET"},{"type":"output_text","text":"and more"},{"type":"input_image","image_url":"https://x.test/a.png"}]}]}`
	wantZones(t, ExtractContent([]byte(body), "/v1/responses"), ZoneFunctionOutput, ZoneFunctionOutput)

	ex := ExtractContent([]byte(body), "/v1/responses")
	require.NotNil(t, ex)
	i := strings.Index(ex.Text, "SECRET")
	require.GreaterOrEqual(t, i, 0)
	masked, ok := ex.ApplyMask([]Span{{Start: i, End: i + len("SECRET"), Replacement: "[MASKED]"}})
	require.True(t, ok)
	assert.NotContains(t, string(masked), "SECRET")

	var after struct {
		Input []struct {
			Output []map[string]any `json:"output"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(masked, &after))
	require.Len(t, after.Input, 1)
	require.Len(t, after.Input[0].Output, 3)
	assert.Equal(t, "retrieved [MASKED]", after.Input[0].Output[0]["text"])
	assert.Equal(t, "and more", after.Input[0].Output[1]["text"])
	assert.Equal(t, "input_image", after.Input[0].Output[2]["type"], "the image part rides along")
}
