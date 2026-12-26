package middleware

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
)

// A request's tool definitions are prompt: names, descriptions and schemas all
// reach the model. They were not counted, and a request carrying twenty long
// tools reserved as if it carried none.
func TestEstimateTokens_CountsToolDefinitions(t *testing.T) {
	t.Parallel()

	schema := `{"type":"object","properties":{"city":{"type":"string","description":"the city to look up"}},"required":["city"]}`
	chatTools := `[{"type":"function","function":{"name":"get_weather","description":"Gets the current weather of a city.","parameters":` + schema + `}}]`
	// A prompt with text of its own: an empty one reserves nothing at all, tools
	// included (see estimateTokens).
	const prompt = "what is the weather like in Osaka today, and tomorrow?"
	plain := estimateFor(t, "/v1/chat/completions", `{"max_tokens":100,"messages":[{"role":"user","content":"`+prompt+`"}]}`)
	withTools := estimateFor(t, "/v1/chat/completions", `{"max_tokens":100,"messages":[{"role":"user","content":"`+prompt+`"}],"tools":`+chatTools+`}`)
	want := token.Estimate("get_weather") + token.Estimate("Gets the current weather of a city.") + token.Estimate(schema)
	assert.Greater(t, plain, 0)
	assert.Equal(t, plain+want, withTools, "chat: name, description and schema each count once")

	// Messages: a flat definition with its schema under input_schema.
	flatTools := `[{"name":"get_weather","description":"Gets the current weather of a city.","input_schema":` + schema + `}]`
	got := estimateFor(t, "/v1/messages", `{"max_tokens":100,"messages":[{"role":"user","content":"`+prompt+`"}],"tools":`+flatTools+`}`)
	assert.Equal(t, withTools, got, "the same definition on the Messages wire estimates the same")

	// Responses: flat, on its own estimator.
	respPlain := estimateFor(t, "/v1/responses", `{"max_output_tokens":100,"input":"`+prompt+`"}`)
	respTools := estimateFor(t, "/v1/responses", `{"max_output_tokens":100,"input":"`+prompt+`","tools":[{"type":"function","name":"get_weather","description":"Gets the current weather of a city.","parameters":`+schema+`}]}`)
	assert.Equal(t, respPlain+want, respTools)

	// Only the prompt counts, the tools are not free: a request made of tools alone reserves for them.
	assert.Greater(t, estimateFor(t, "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],"tools":`+chatTools+`}`), 0)

	// What cannot be read contributes nothing rather than failing the estimate.
	var raw json.RawMessage
	assert.Equal(t, 0, toolsTokens(raw))
	assert.Equal(t, 0, toolsTokens(json.RawMessage(`{"not":"an array"}`)))
	assert.Equal(t, 0, toolsTokens(json.RawMessage(`[{"type":"function","function":"not an object"}]`)))
	assert.Equal(t, 0, toolsTokens(json.RawMessage(`[{"type":"web_search"}]`)), "a definition with no text adds nothing")
}
