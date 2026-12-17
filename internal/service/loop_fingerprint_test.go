package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expectedHash pins the documented algorithm: sha256 hex over the request
// object re-marshaled with the volatile top-level keys removed (map keys
// marshal in sorted order, so the form is stable).
func expectedHash(t *testing.T, body string) string {
	t.Helper()
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &top))
	for k := range top {
		if volatileTopLevelKeys[k] {
			delete(top, k)
		}
	}
	b, err := json.Marshal(top)
	require.NoError(t, err)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestLoopFingerprint_VolatileKeysDoNotMoveHash(t *testing.T) {
	t.Parallel()
	base := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	// Each variant changes ONLY volatile keys; the resend of the same logical
	// request must land on the same prompt_hash every time.
	variants := []string{
		base,
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","stream":false,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","user":"user-42","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","metadata":{"trace":"abc"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","prompt_cache_key":"cache-1","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","x_context":{"template":"t"},"messages":[{"role":"user","content":"hi"}]}`,
	}
	want := expectedHash(t, base)
	require.Len(t, want, 64, "sha256 hex must fill usage_logs.prompt_hash")
	for _, v := range variants {
		fp := LoopFingerprint([]byte(v))
		assert.Equal(t, want, fp.Hash, "variant %s must keep the base hash", v)
	}
}

func TestLoopFingerprint_DifferentBodiesHashDifferently(t *testing.T) {
	t.Parallel()
	a := LoopFingerprint([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	b := LoopFingerprint([]byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`))
	c := LoopFingerprint([]byte(`{"model":"m2","messages":[{"role":"user","content":"hi"}]}`))
	require.NotEmpty(t, a.Hash)
	assert.NotEqual(t, a.Hash, b.Hash, "different messages must hash differently")
	assert.NotEqual(t, a.Hash, c.Hash, "different model must hash differently")
}

func TestLoopFingerprint_TableDriven(t *testing.T) {
	t.Parallel()
	openAILoop := `{"model":"m","messages":[
		{"role":"user","content":"weather in Osaka?"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_a1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Osaka\"}"}}]},
		{"role":"tool","tool_call_id":"call_a1","content":"sunny"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_b2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Osaka\"}"}}]}
	]}`
	openAIArgsSpacing := `{"model":"m","messages":[
		{"role":"user","content":"weather in Osaka?"},
		{"role":"assistant","tool_calls":[{"id":"t1","function":{"name":"get_weather","arguments":"{\"city\":\"Osaka\"}"}}]},
		{"role":"tool","content":"sunny"},
		{"role":"assistant","tool_calls":[{"id":"t2","function":{"name":"get_weather","arguments":"{ \"city\": \"Osaka\" }"}}]}
	]}`
	openAIArgsDiffer := `{"model":"m","messages":[
		{"role":"user","content":"weather in Osaka?"},
		{"role":"assistant","tool_calls":[{"id":"t1","function":{"name":"get_weather","arguments":"{\"city\":\"Osaka\"}"}}]},
		{"role":"tool","content":"sunny"},
		{"role":"assistant","tool_calls":[{"id":"t2","function":{"name":"get_weather","arguments":"{\"city\":\"Kyoto\"}"}}]}
	]}`
	openAIArgsNonJSON := `{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","tool_calls":[{"id":"t1","function":{"name":"lookup","arguments":"let me check"}}]},
		{"role":"tool","content":"ok"},
		{"role":"assistant","tool_calls":[{"id":"t2","function":{"name":"lookup","arguments":"  let me check  "}}]}
	]}`
	anthropicLoop := `{"model":"claude","messages":[
		{"role":"user","content":"weather in Osaka?"},
		{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"tu1","name":"get_weather","input":{"city":"Osaka"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"sunny"}]},
		{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"tu2","name":"get_weather","input":{"city":"Osaka"}}]}
	]}`
	anthropicTextDiffers := `{"model":"claude","messages":[
		{"role":"user","content":"weather in Osaka?"},
		{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"tu1","name":"get_weather","input":{"city":"Osaka"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"sunny"}]},
		{"role":"assistant","content":[{"type":"text","text":"checking again"},{"type":"tool_use","id":"tu2","name":"get_weather","input":{"city":"Osaka"}}]}
	]}`
	responsesLoop := `{"model":"m","input":[
		{"type":"function_call","call_id":"c1","name":"get_weather","arguments":"{\"city\":\"Osaka\"}"},
		{"type":"function_call_output","call_id":"c1","output":"sunny"},
		{"type":"function_call","call_id":"c9","name":"get_weather","arguments":"{\"city\":\"Osaka\"}"}
	]}`
	noRepetition := `{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"hello there"}
	]}`
	noAssistant := `{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"user","content":"again"}
	]}`

	cases := []struct {
		name      string
		body      string
		wantHash  string // "" = must be non-empty (computed), "empty" = must be ""
		wantDepth int
	}{
		{"openai tool_calls loop: ids differ, depth 2", openAILoop, "", 2},
		{"openai arguments whitespace normalized", openAIArgsSpacing, "", 2},
		{"openai arguments differ: depth 1", openAIArgsDiffer, "", 1},
		{"openai non-JSON arguments compared trimmed", openAIArgsNonJSON, "", 2},
		{"anthropic tool_use loop", anthropicLoop, "", 2},
		{"anthropic text differs: depth 1", anthropicTextDiffers, "", 1},
		{"responses function_call loop: call_ids ignored", responsesLoop, "", 2},
		{"no repetition: depth 1", noRepetition, "", 1},
		{"no assistant items: depth 0", noAssistant, "", 0},
		{"no conversation: depth 0, hash present", `{"model":"m"}`, "", 0},
		{"messages null: depth 0", `{"model":"m","messages":null}`, "", 0},
		{"input as string: depth 0", `{"model":"m","input":"tell me a joke"}`, "", 0},
		{"empty body", ``, "empty", 0},
		{"non-JSON body", `not json at all`, "empty", 0},
		{"JSON array body", `[1,2,3]`, "empty", 0},
		{"JSON null body", `null`, "empty", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := LoopFingerprint([]byte(tc.body))
			if tc.wantHash == "empty" {
				assert.Empty(t, fp.Hash)
			} else {
				require.NotEmpty(t, fp.Hash)
				assert.Equal(t, expectedHash(t, tc.body), fp.Hash)
			}
			assert.Equal(t, tc.wantDepth, fp.Depth)
		})
	}
}

func TestLoopFingerprint_OpenAIDepthSkipsInterleavedItems(t *testing.T) {
	t.Parallel()
	// assistant → tool result → assistant → tool result → assistant, all
	// identical tool calls: the run closes the conversation through two
	// interleaved tool results → depth 3.
	body := `{"model":"m","messages":[
		{"role":"user","content":"w?"},
		{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"f","arguments":"1"}}]},
		{"role":"tool","content":"r"},
		{"role":"assistant","tool_calls":[{"id":"b","function":{"name":"f","arguments":"1"}}]},
		{"role":"tool","content":"r"},
		{"role":"assistant","tool_calls":[{"id":"c","function":{"name":"f","arguments":"1"}}]}
	]}`
	assert.Equal(t, 3, LoopFingerprint([]byte(body)).Depth)
}

func TestLoopFingerprint_DepthCappedAt99(t *testing.T) {
	t.Parallel()
	identical := `{"role":"assistant","tool_calls":[{"id":"x","function":{"name":"f","arguments":"1"}}]}`
	var sb strings.Builder
	sb.WriteString(`{"model":"m","messages":[{"role":"user","content":"go"}`)
	for i := 0; i < 120; i++ { // far past the cap
		sb.WriteString(",")
		sb.WriteString(identical)
	}
	sb.WriteString(`]}`)
	assert.Equal(t, 99, LoopFingerprint([]byte(sb.String())).Depth)
}

func TestLoopFingerprint_OversizedBody(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("x", 1<<20) // body ends up > 1 MiB
	big := `{"model":"m","stream":true,"pad":"` + pad + `"}`
	fp := LoopFingerprint([]byte(big))
	sum := sha256.Sum256([]byte(big))
	assert.Equal(t, hex.EncodeToString(sum[:]), fp.Hash, "oversized bodies hash the RAW bytes (no parse)")
	assert.Equal(t, 0, fp.Depth, "oversized bodies record no depth")

	// Same raw bytes → same hash; a raw-level difference (the stream flip is
	// inside the bytes here) → different hash. Documented trade-off.
	assert.Equal(t, fp.Hash, LoopFingerprint([]byte(big)).Hash)
	assert.NotEqual(t, fp.Hash, LoopFingerprint([]byte(`{"model":"m","pad":"`+pad+`"}`)).Hash)
}
