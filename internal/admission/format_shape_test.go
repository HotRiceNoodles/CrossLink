package admission

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Structured outputs have DIFFERENT wire shapes on the two protocols:
//
//	openai    response_format        {"type":"json_schema","json_schema":{"name","strict","schema"}}
//	anthropic output_config.format   {"type":"json_schema","schema"}
//
// The envelope keeps the source protocol's shape; the outbound adapters rewrite
// it for the upstream's own protocol. A key rename (the old behaviour) sent
// each protocol the other's shape and was rejected.

const schema = `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`

func TestOutputConfigForAnthropic_RewritesOpenAIShapeAndKeepsOwn(t *testing.T) {
	t.Parallel()

	// openai-inbound → anthropic upstream: flattened, name / strict dropped.
	got := OutputConfigForAnthropic("openai", json.RawMessage(
		`{"effort":"high","format":{"type":"json_schema","json_schema":{"name":"out","strict":true,"schema":`+schema+`}}}`))
	assert.JSONEq(t, `{"effort":"high","format":{"type":"json_schema","schema":`+schema+`}}`, string(got))

	// anthropic-inbound → anthropic upstream: verbatim.
	own := json.RawMessage(`{"format":{"type":"json_schema","schema":` + schema + `}}`)
	assert.Equal(t, own, OutputConfigForAnthropic("anthropic", own))

	// A format Anthropic cannot express is dropped; the rest of the object stays.
	got = OutputConfigForAnthropic("openai", json.RawMessage(`{"effort":"low","format":{"type":"json_object"}}`))
	assert.JSONEq(t, `{"effort":"low"}`, string(got))
	got = OutputConfigForAnthropic("openai", json.RawMessage(`{"format":{"type":"text"}}`))
	assert.Empty(t, got, "nothing left to forward")
	got = OutputConfigForAnthropic("openai", json.RawMessage(`{"format":{"type":"json_schema","json_schema":{"name":"x"}}}`))
	assert.Empty(t, got, "a json_schema without a schema is not a format")
}

func TestFormatForOpenAI_NestsAnthropicShapeAndKeepsOwn(t *testing.T) {
	t.Parallel()

	// anthropic-inbound → openai upstream: nested, with the name openai requires.
	got := FormatForOpenAI("anthropic", json.RawMessage(`{"type":"json_schema","schema":`+schema+`}`))
	assert.JSONEq(t, `{"type":"json_schema","json_schema":{"name":"response","schema":`+schema+`}}`, string(got))

	// A type-less format is a json_schema on Anthropic's wire.
	got = FormatForOpenAI("anthropic", json.RawMessage(`{"schema":`+schema+`}`))
	assert.JSONEq(t, `{"type":"json_schema","json_schema":{"name":"response","schema":`+schema+`}}`, string(got))

	// openai-inbound → openai upstream: verbatim (never re-wrapped).
	own := json.RawMessage(`{"type":"json_schema","json_schema":{"name":"out","strict":true,"schema":` + schema + `}}`)
	assert.Equal(t, own, FormatForOpenAI("openai", own))
	assert.Equal(t, own, FormatForOpenAI("anthropic", own), "an already-nested format is not wrapped again")

	// openai-native types pass through untouched.
	for _, typ := range []string{`{"type":"text"}`, `{"type":"json_object"}`} {
		assert.Equal(t, json.RawMessage(typ), FormatForOpenAI("anthropic", json.RawMessage(typ)))
	}

	// Round trip: openai → anthropic (flat) → openai again, the schema intact.
	flatObject := OutputConfigForAnthropic("openai", json.RawMessage(`{"format":`+string(own)+`}`))
	var oc struct{ Format json.RawMessage }
	require.NoError(t, json.Unmarshal(flatObject, &oc))
	again := FormatForOpenAI("anthropic", oc.Format)
	assert.JSONEq(t, `{"type":"json_schema","json_schema":{"name":"response","schema":`+schema+`}}`, string(again))
}
