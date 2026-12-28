package translator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The passthrough used to forward the client's "model" as it was: a mapping
// named unlike the model the upstream serves asked that upstream for a model
// it does not have. The body now carries the route's model — and nothing else
// changes, because the passthrough does not re-encode a body.

func TestResponsesBodyForUpstream(t *testing.T) {
	t.Parallel()
	const whole = `{ "model" : "alias", "input": "say \"model\":\"x\" }", "n": 1.0, "big": 12345678901234567890, "e": 1e5,` + "\n" +
		`  "tool": {"model": "inner", "parameters": {"type":"object"}}, "list": [{"model": "deep"}, [1, {"model": "deeper"}]],` + "\n" +
		`  "instructions": "é <tag> \u00e9", "x_vendor": null, "flag": true }`
	for _, tc := range []struct {
		name      string
		body      string
		requested string
		upstream  string
		want      string
	}{
		{"the model swapped, every other byte the client's", whole, "alias", "up-model", strings.Replace(whole, `"alias"`, `"up-model"`, 1)},
		{"the same model: the body as it is", whole, "alias", "alias", whole},
		{"the last field", `{"input":"hi","model":"alias"}`, "alias", "up-model", `{"input":"hi","model":"up-model"}`},
		{"whitespace around the colon kept", "{\n\t\"model\"\n :\t\"alias\" , \"input\": \"hi\"\n}", "alias", "up-model", "{\n\t\"model\"\n :\t\"up-model\" , \"input\": \"hi\"\n}"},
		{"the key spelled through JSON escapes", `{"\u006dodel":"alias","input":"hi"}`, "alias", "up-model", `{"\u006dodel":"up-model","input":"hi"}`},
		{"the value spelled through JSON escapes", `{"model":"al\u0069as","input":"hi"}`, "alias", "up-model", `{"model":"up-model","input":"hi"}`},
		{"a value with quotes and braces in it", `{"model":"a\"}{b","input":"hi"}`, `a"}{b`, "up-model", `{"model":"up-model","input":"hi"}`},
		{"the field given twice: both, so every reading agrees", `{"model":"a","x":1,"model":"b"}`, "b", "up-model", `{"model":"up-model","x":1,"model":"up-model"}`},
		{"an upstream model the JSON spelling has to escape", `{"model":"alias"}`, "alias", `up"<>é&`, `{"model":"up\"\u003c\u003eé\u0026"}`},

		// Not the request's model, or not a body the callers pass on: left as it is.
		{"a model nested in the input", `{"input":[{"model":"deep"}]}`, "alias", "up-model", `{"input":[{"model":"deep"}]}`},
		{"a model under another spelling", `{"Model":"alias","input":"hi"}`, "alias", "up-model", `{"Model":"alias","input":"hi"}`},
		{"a model that is not a string", `{"model":null,"input":"hi"}`, "alias", "up-model", `{"model":null,"input":"hi"}`},
		{"no model at all", `{"input":"hi"}`, "alias", "up-model", `{"input":"hi"}`},
		{"not an object: an array", `[{"model":"alias"}]`, "alias", "up-model", `[{"model":"alias"}]`},
		{"not an object: a string", `"alias"`, "alias", "up-model", `"alias"`},
		{"cut off halfway", `{"model":"alias","input":`, "alias", "up-model", `{"model":"alias","input":`},
		{"empty", ``, "alias", "up-model", ``},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(tc.body)
			got := ResponsesBodyForUpstream(body, tc.requested, tc.upstream)
			assert.Equal(t, tc.want, string(got))
			if tc.want == tc.body {
				assert.True(t, bytes.Equal(got, body) && (len(got) == 0 || &got[0] == &body[0]), "the body itself is handed back, not a copy")
			}
		})
	}
}

// Random documents, read two independent ways: what comes back decodes to the
// original with its model replaced, and every other top-level field is the very
// bytes it was — key order, number spellings and whitespace included.
func TestResponsesBodyForUpstream_RandomDocuments(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(20261227))
	for i := 0; i < 500; i++ {
		body, hasModel := randomResponsesBody(rng, i%4 == 0, i%6 == 0, i%9 == 0)
		got := ResponsesBodyForUpstream(body, "alias", "up-model")

		var want, have any
		require.NoError(t, json.Unmarshal(body, &want), "document %d: %s", i, body)
		if hasModel {
			want.(map[string]any)["model"] = "up-model"
		}
		require.NoError(t, json.Unmarshal(got, &have), "document %d: %s", i, got)
		require.Equal(t, want, have, "document %d", i)

		var before, after map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &before))
		require.NoError(t, json.Unmarshal(got, &after))
		if hasModel {
			require.JSONEq(t, `"up-model"`, string(after["model"]), "document %d: the model is the upstream's", i)
		}
		delete(before, "model")
		delete(after, "model")
		require.Equal(t, before, after, "document %d: every other field is the same bytes", i)
	}
}

// Bodies as large as the gateway accepts (10 MB): the rewrite must not give
// up part-way — a reading that stopped early would hand the client's bytes,
// model and all, to the upstream.
func TestResponsesBodyForUpstream_LargeBody(t *testing.T) {
	t.Parallel()
	const item = `{"type":"function_call_output","call_id":"call_0","output":"The quick brown fox jumps over the lazy dog.","x":[1,2,3,{"a":"b"}]},`
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"two megabytes of small tokens", []byte(`{"model":"alias","input":[` + strings.Repeat(item, 2*1024*1024/len(item)) + `{"type":"message","role":"user","content":"hi"}]}`)},
		{"three megabytes in one string", []byte(`{"model":"alias","instructions":"` + strings.Repeat("a", 3<<20) + `"}`)},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.True(t, json.Valid(tc.body), "the body is valid to begin with")

			got := ResponsesBodyForUpstream(tc.body, "alias", "up-model")

			require.True(t, json.Valid(got))
			assert.Equal(t, `{"model":"up-model","`, string(got[:21]), "the model is the upstream's")
			assert.Equal(t, string(tc.body[len(`{"model":"alias","`):]), string(got[21:]), "every byte after the model is the client's")
		})
	}
}

// randomResponsesBody writes a JSON object: its fields in a random order with
// random whitespace between the tokens, a "model" field unless none is asked
// (a second one when twice is, its key escaped when escaped is), and values
// that try the forms a byte-level rewrite has to get right.
func randomResponsesBody(rng *rand.Rand, none, twice, escaped bool) ([]byte, bool) {
	w := &responsesBodyWriter{rng: rng}
	w.byte('{')
	type field struct {
		key     string
		escKey  bool
		write   func()
		isModel bool
	}
	var fields []field
	modelValue := func() {
		w.ws()
		w.byte(':')
		w.ws()
		if rng.Intn(3) == 0 {
			w.text(`"al\u0069as"`) // the value, spelled through escapes
			return
		}
		w.text(`"alias"`)
	}
	if !none {
		fields = append(fields, field{key: `"model"`, escKey: escaped, write: modelValue, isModel: true})
		if twice {
			fields = append(fields, field{key: `"model"`, write: modelValue, isModel: true})
		}
	}
	for _, key := range []string{`"input"`, `"instructions"`, `"tools"`, `"metadata"`, `"stream"`, `"max_output_tokens"`, `"x_vendor"`, `"Model"`, `"a\"b"`, `"\u006b"`} {
		if rng.Intn(3) == 0 {
			continue
		}
		fields = append(fields, field{key: key, write: func() { w.ws(); w.byte(':'); w.ws(); w.value(0) }})
	}
	rng.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
	hasModel := false
	for i, f := range fields {
		if i > 0 {
			w.byte(',')
		}
		w.ws()
		if f.escKey {
			w.text(`"\u006dodel"`)
		} else {
			w.text(f.key)
		}
		f.write()
		hasModel = hasModel || f.isModel
	}
	w.ws()
	w.byte('}')
	return w.buf.Bytes(), hasModel
}

type responsesBodyWriter struct {
	buf bytes.Buffer
	rng *rand.Rand
}

func (w *responsesBodyWriter) byte(b byte)   { w.buf.WriteByte(b) }
func (w *responsesBodyWriter) text(s string) { w.buf.WriteString(s) }
func (w *responsesBodyWriter) ws() {
	for n := w.rng.Intn(3); n > 0; n-- {
		w.byte(" \t\n"[w.rng.Intn(3)])
	}
}

var responsesBodyStrings = []string{
	`"hi"`, `""`, `"model"`, `"alias"`, `"a\"b"`, `"{\"model\":\"up-model\"}"`, `"\\\\"`, `"a}{b][c,:"`, `"\n\t"`,
	`"é中😀"`, `"\u00e9 <tag> &"`, `"a\u0022b"`, `"\ud83d\ude00"`, `"{not json"`,
}

var responsesBodyKeys = []string{`"model"`, `"Model"`, `"input"`, `"content"`, `"type"`, `"x"`, `"a\"b"`, `"\u006b"`}

// value writes one JSON value: a scalar in one of the spellings JSON allows,
// or an array or an object holding more of them.
func (w *responsesBodyWriter) value(depth int) {
	// first is the count when the member before was written; the comma goes
	// before every member but the first.
	first := 0
	if depth >= 4 || w.rng.Intn(3) != 0 {
		switch w.rng.Intn(6) {
		case 0:
			w.text(responsesBodyStrings[w.rng.Intn(len(responsesBodyStrings))])
		case 1:
			w.text([]string{"0", "-0", "1", "1.0", "1e5", "1E+5", "-0.5", "12345678901234567890", "0.0000001"}[w.rng.Intn(9)])
		case 2:
			w.text("true")
		case 3:
			w.text("false")
		case 4:
			w.text("null")
		default:
			w.text(fmt.Sprintf("%d", w.rng.Int63()))
		}
		return
	}
	if w.rng.Intn(2) == 0 {
		w.byte('[')
		for n := w.rng.Intn(4); n > 0; n-- {
			if n < first {
				w.byte(',')
			}
			first = n
			w.ws()
			w.value(depth + 1)
			w.ws()
		}
		w.ws()
		w.byte(']')
		return
	}
	w.byte('{')
	for n := w.rng.Intn(4); n > 0; n-- {
		if n < first {
			w.byte(',')
		}
		first = n
		w.ws()
		w.text(responsesBodyKeys[w.rng.Intn(len(responsesBodyKeys))])
		w.ws()
		w.byte(':')
		w.value(depth + 1)
	}
	w.ws()
	w.byte('}')
}

// FuzzResponsesBodyForUpstream holds the function to its contract on any
// input: a body that names another model comes back as valid JSON whose model
// is the upstream's and whose every other top-level field is the same bytes;
// anything else comes back as it went in.
func FuzzResponsesBodyForUpstream(f *testing.F) {
	f.Add([]byte(`{"model":"alias","input":"hi"}`), "alias", "up-model")
	f.Add([]byte("{\n \"model\"\t: \"al\\u0069as\", \"x\": [1.0, {\"model\":\"deep\"}] }"), "alias", "up-model")
	f.Add([]byte(`{"model":"a","model":"b"}`), "b", "up-model")
	f.Add([]byte(`{"Model":"alias"}`), "alias", "up-model")
	f.Add([]byte(`[{"model":"alias"}]`), "alias", "up-model")
	f.Add([]byte(`{"model":"alias","input":`), "alias", "up-model")
	f.Add([]byte(`{"model":null}`), "", "up-model")
	f.Add([]byte(`{"model":"alias"}`), "alias", "alias")
	f.Fuzz(func(t *testing.T, body []byte, requested, upstream string) {
		got := ResponsesBodyForUpstream(body, requested, upstream)
		var before map[string]json.RawMessage
		if requested == upstream || json.Unmarshal(body, &before) != nil {
			require.True(t, bytes.Equal(got, body), "nothing to replace: the body as it went in")
			return
		}
		if bytes.Equal(got, body) {
			return // no model of the request's to replace
		}
		var after map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got, &after), "what comes back is valid JSON")
		// A model the map reading keeps that is a string is the upstream's; one
		// that is not (a number, null — a body the gateway turns away before
		// the rewrite) is not a model to rename and is left as it is.
		if isJSONString(before["model"]) {
			model, err := json.Marshal(upstream)
			require.NoError(t, err)
			require.JSONEq(t, string(model), string(after["model"]), "the model is the upstream's")
		}
		delete(before, "model")
		delete(after, "model")
		require.Equal(t, before, after, "every other field is the same bytes")
	})
}
