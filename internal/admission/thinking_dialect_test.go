package admission

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The thinking switch has no standard name: where an upstream reads it is a
// mapping-level declaration, and these are the forms it may take.

func TestThinkingSwitchTarget(t *testing.T) {
	t.Parallel()

	for dialect := range ThinkingDialects {
		parent, name, nested := ThinkingSwitchTarget(dialect)
		if parent == "chat_template_kwargs" {
			assert.True(t, nested, dialect)
			assert.NotEmpty(t, name, dialect)
		} else {
			assert.False(t, nested, dialect)
			assert.Equal(t, dialect, parent, dialect)
			assert.Empty(t, name, dialect)
		}
	}
	// A mapping that declared nothing — or an unknown value — names no target.
	_, _, nested := ThinkingSwitchTarget("")
	assert.False(t, nested)
}

func TestThinkingSwitch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw  string
		on   bool
		isOK bool
	}{
		{`{"type":"disabled"}`, false, true},
		{`{"type":"enabled"}`, true, true},
		{`{"type":"adaptive","display":"summarized"}`, true, true},
		{`{"type":"enabled","budget_tokens":2048}`, true, true},
		{`true`, true, true},
		{`false`, false, true},
		// Absent, or a shape the gateway does not recognize: not a switch.
		{`null`, false, false},
		{``, false, false},
		{`{"type":"between_tools"}`, false, false},
		{`{"type":"enabled"`, false, false},
		{`"disabled"`, false, false},
		{`{"budget_tokens":2048}`, false, false},
	} {
		on, ok := ThinkingSwitch(json.RawMessage(tc.raw))
		assert.Equal(t, tc.isOK, ok, "%s: ok", tc.raw)
		assert.Equal(t, tc.on, on, "%s: on", tc.raw)
	}
}

func TestThinkingStrips(t *testing.T) {
	t.Parallel()

	strips := ThinkingStrips(json.RawMessage(`{"type":"enabled","budget_tokens":2048,"display":"omitted"}`))
	assert.Equal(t, []string{"thinking.budget_tokens", "thinking.display"}, strips, "sorted; the switch itself stays")

	assert.Empty(t, ThinkingStrips(json.RawMessage(`{"type":"disabled"}`)))
	assert.Empty(t, ThinkingStrips(json.RawMessage(`true`)))
	assert.Empty(t, ThinkingStrips(nil))
}

func TestEffortSwitch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		effort string
		on     bool
		isOK   bool
	}{
		{"low", false, true},
		{"none", false, true},
		{"medium", true, true},
		{"high", true, true},
		{"xhigh", true, true},
		{"", false, false}, // no effort sent: it decides nothing
	} {
		on, ok := EffortSwitch(tc.effort)
		assert.Equal(t, tc.isOK, ok, tc.effort)
		assert.Equal(t, tc.on, on, tc.effort)
	}
	assert.Equal(t, "low", ThinkingEffort(false))
	assert.Equal(t, "high", ThinkingEffort(true))
}
