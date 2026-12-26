package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A text block always carries its text, empty included. The field is omitted
// when empty, so an upstream that answered with nothing came out as
// {"type":"text"} — not a text block to a typed client, which builds one from
// the field and found none.
func TestContentBlock_TextBlockAlwaysCarriesItsText(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(ContentBlock{Type: "text"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"text","text":""}`, string(raw))

	raw, err = json.Marshal(ContentBlock{Type: "text", CacheControl: json.RawMessage(`{"type":"ephemeral"}`)})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"text","text":"","cache_control":{"type":"ephemeral"}}`, string(raw), "the other fields stay")

	raw, err = json.Marshal(ContentBlock{Type: "text", Text: "hi"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"text","text":"hi"}`, string(raw))

	// Only text blocks: no stray "text" appears on any other type.
	raw, err = json.Marshal(ContentBlock{Type: "tool_use", ID: "t1", Name: "f", Input: json.RawMessage(`{}`)})
	require.NoError(t, err)
	assert.Equal(t, `{"type":"tool_use","id":"t1","name":"f","input":{}}`, string(raw))
}
