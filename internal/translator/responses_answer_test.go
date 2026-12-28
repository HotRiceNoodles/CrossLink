package translator

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The answer direction: the passthrough's answer names the model the client
// asked for, not the one the upstream served the request under — as the
// translated, chat and messages lanes build theirs. The answer used to reach
// the client naming the upstream's model, which a mapping may give another
// name than the one it is asked for.

func TestResponsesAnswerForClient(t *testing.T) {
	t.Parallel()
	const whole = `{ "id": "resp_1", "object": "response", "created_at": 1.7e9, "status": "completed", "model": "gpt-real-2026",` + "\n" +
		`  "output": [{"type":"function_call","id":"fc_1","name":"f","arguments":"{\"model\":\"x\"}","metadata":{"model":"not the answer's"}}],` + "\n" +
		`  "instructions": "say \"model\"", "usage": {"input_tokens": 3, "output_tokens": 1.0} }`
	for _, tc := range []struct {
		name   string
		answer string
		model  string
		want   string
	}{
		{"the answer names the client's model, every other byte the upstream's", whole, "alias", strings.Replace(whole, `"model": "gpt-real-2026"`, `"model": "alias"`, 1)},
		{"already the client's model: the answer as it is", whole, "gpt-real-2026", whole},
		{"a dated variant of the model the client asked for", `{"model":"alias-2026-03-01","id":"r"}`, "alias", `{"model":"alias","id":"r"}`},
		{"the key spelled through JSON escapes", `{"\u006dodel":"upstream","id":"r"}`, "alias", `{"\u006dodel":"alias","id":"r"}`},
		{"the value spelled through JSON escapes", `{"model":"up\u0073tream","id":"r"}`, "alias", `{"model":"alias","id":"r"}`},
		{"the field given twice: both", `{"model":"a","x":1,"model":"b"}`, "alias", `{"model":"alias","x":1,"model":"alias"}`},
		{"a client model the JSON spelling has to escape", `{"model":"upstream"}`, `al"<>ias`, `{"model":"al\"\u003c\u003eias"}`},

		// Not the answer's model, or not an answer: left as it is.
		{"no model", `{"id":"r","status":"completed"}`, "alias", `{"id":"r","status":"completed"}`},
		{"a model that is not a string", `{"model":null,"id":"r"}`, "alias", `{"model":null,"id":"r"}`},
		{"a model only nested in the answer", `{"id":"r","metadata":{"model":"upstream"}}`, "alias", `{"id":"r","metadata":{"model":"upstream"}}`},
		{"a model under another spelling", `{"Model":"upstream","id":"r"}`, "alias", `{"Model":"upstream","id":"r"}`},
		{"not an object: an array", `[{"model":"upstream"}]`, "alias", `[{"model":"upstream"}]`},
		{"cut off halfway", `{"model":"upstream","id":`, "alias", `{"model":"upstream","id":`},
		{"something after the object", `{"model":"upstream"} x`, "alias", `{"model":"upstream"} x`},
		{"empty", ``, "alias", ``},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			answer := []byte(tc.answer)
			got := ResponsesAnswerForClient(answer, tc.model)
			assert.Equal(t, tc.want, string(got))
			if tc.want == tc.answer {
				assert.True(t, bytes.Equal(got, answer) && (len(got) == 0 || &got[0] == &answer[0]), "the answer itself is handed back, not a copy")
			}
		})
	}
}

func TestResponsesEventForClient(t *testing.T) {
	t.Parallel()
	const created = `{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"gpt-real-2026","metadata":{"model":"not the event's"},"output":[]}}`
	const delta = `{"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","delta":"say \"model\""}`
	for _, tc := range []struct {
		name    string
		event   string
		want    string
		renamed bool
	}{
		{"a response object: its model is the client's", created, strings.Replace(created, `"model":"gpt-real-2026"`, `"model":"alias"`, 1), true},
		{"keys after the response object", `{"type":"x","response":{"model":"up","id":"r"},"sequence_number":0}`, `{"type":"x","response":{"model":"alias","id":"r"},"sequence_number":0}`, true},
		{"the field given twice: both response objects", `{"response":{"model":"a"},"response":{"model":"b"}}`, `{"response":{"model":"alias"},"response":{"model":"alias"}}`, true},
		{"a failed response: the model is renamed, the upstream's error is not", `{"type":"response.failed","response":{"id":"r","status":"failed","model":"up","error":{"code":"server_error","message":"no such model: up"}}}`, `{"type":"response.failed","response":{"id":"r","status":"failed","model":"alias","error":{"code":"server_error","message":"no such model: up"}}}`, true},
		{"the key spelled through JSON escapes", `{"response":{"\u006dodel":"up"}}`, `{"response":{"\u006dodel":"alias"}}`, true},
		{"a delta carrying the text of a model: as it is", delta, delta, false},
		{"a model at the top level of the event is not the response's", `{"type":"response.output_text.delta","model":"up","delta":"a"}`, `{"type":"response.output_text.delta","model":"up","delta":"a"}`, false},
		{"already the client's model", `{"response":{"model":"alias","id":"r"}}`, `{"response":{"model":"alias","id":"r"}}`, false},
		{"a response without a model", `{"response":{"id":"r"}}`, `{"response":{"id":"r"}}`, false},
		{"a response whose model is not a string", `{"response":{"model":null}}`, `{"response":{"model":null}}`, false},
		{"a response that is not an object", `{"type":"x","response":"up"}`, `{"type":"x","response":"up"}`, false},
		{"not an object", `"up"`, `"up"`, false},
		{"cut off halfway", `{"response":{"model":"up"`, `{"response":{"model":"up"`, false},
		{"empty", ``, ``, false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			event := []byte(tc.event)
			got := ResponsesEventForClient(event, "alias")
			assert.Equal(t, tc.want, string(got))
			if !tc.renamed {
				assert.True(t, bytes.Equal(got, event) && (len(got) == 0 || &got[0] == &event[0]), "the event itself is handed back, not a copy")
			}
		})
	}
}

// Random answers and events, read two independent ways: what comes back decodes
// to the original with the model replaced, and everything else — the event's
// other fields, the response's other fields — is the very bytes it was. The
// models the upstream names vary (another name, the client's own, one spelled
// through escapes, none, two), so both the rename and the body left alone are
// met.
func TestResponsesAnswerForClient_RandomDocuments(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(20261228))
	renamed := map[string]int{}
	for i := 0; i < 600; i++ {
		// An answer: an object whose own models sit among random fields.
		w := &responsesBodyWriter{rng: rng}
		randomModelledObject(w, rng, i)
		answer := w.buf.Bytes()
		require.True(t, json.Valid(answer), "the generator writes valid JSON: %s", answer)
		got := ResponsesAnswerForClient(answer, "alias")
		if !bytes.Equal(answer, got) {
			renamed["answer"]++
		}
		checkRenamedOnly(t, answer, got, "alias", "")

		// An event: random fields around a "response" that is such an object —
		// or, now and then, something else.
		w = &responsesBodyWriter{rng: rng}
		w.byte('{')
		first := true
		randomMembers(w, rng, &first)
		w.member(&first, `"response"`, func() {
			w.ws()
			if i%5 == 0 {
				w.value(1)
			} else {
				randomModelledObject(w, rng, i)
			}
		})
		randomMembers(w, rng, &first)
		w.ws()
		w.byte('}')
		event := w.buf.Bytes()
		require.True(t, json.Valid(event), "the generator writes valid JSON: %s", event)
		got = ResponsesEventForClient(event, "alias")
		if !bytes.Equal(event, got) {
			renamed["event"]++
		}
		checkRenamedOnly(t, event, got, "alias", "response")
	}
	// The documents must have exercised the rename, not only the body left alone.
	assert.Greater(t, renamed["answer"], 150, "answers renamed")
	assert.Greater(t, renamed["event"], 100, "events renamed")
}

// member writes one member of the object being written — the comma before it
// unless it is the first; *first is cleared then — with random whitespace
// around it.
func (w *responsesBodyWriter) member(first *bool, key string, value func()) {
	if !*first {
		w.byte(',')
	}
	*first = false
	w.ws()
	w.text(key)
	w.byte(':')
	value()
}

// randomMembers writes zero or more random members: a random key with a random
// value. The keys include "model", so that a model which is not the renamed
// one is met.
func randomMembers(w *responsesBodyWriter, rng *rand.Rand, first *bool) {
	for n := rng.Intn(3); n > 0; n-- {
		key := responsesBodyKeys[rng.Intn(len(responsesBodyKeys))]
		w.member(first, key, func() { w.value(1) })
	}
}

// randomModelledObject writes an object with as many model fields as
// modelCount says — the key or the value spelled through escapes now and then,
// the value another model's or the client's — among random members.
func randomModelledObject(w *responsesBodyWriter, rng *rand.Rand, i int) {
	w.byte('{')
	first := true
	randomMembers(w, rng, &first)
	for k, models := 0, modelCount(i); k < models; k++ {
		key := `"model"`
		if i%9 == 0 {
			key = `"\u006dodel"`
		}
		w.member(&first, key, func() {
			w.ws()
			switch {
			case i%4 == 0:
				w.text(`"alias"`) // already the client's
			case i%6 == 0:
				w.text(`"up\u0073tream"`)
			default:
				w.text(`"upstream"`)
			}
		})
		randomMembers(w, rng, &first)
	}
	w.ws()
	w.byte('}')
}

// modelCount is how many model fields the i-th random object carries: none
// every seventh, two every eleventh, else one.
func modelCount(i int) int {
	switch {
	case i%7 == 0:
		return 0
	case i%11 == 0:
		return 2
	}
	return 1
}

// checkRenamedOnly holds got to what a rename of body's model fields to model,
// in the object at path, may be: either the very bytes of body, or valid JSON
// that differs from body in those fields alone — each carrying model — and in
// nothing else. A body that is not valid JSON must come back as it went. A
// path field given more than once is not checked: the map reading below would
// see one of them, the rename reads each.
func checkRenamedOnly(t *testing.T, body, got []byte, model, path string) {
	t.Helper()
	var before map[string]json.RawMessage
	if json.Unmarshal(body, &before) != nil {
		require.True(t, bytes.Equal(body, got), "not JSON: the body as it went in\n%s", body)
		return
	}
	if path != "" && repeatedField(body, path) {
		return
	}
	if bytes.Equal(body, got) {
		return
	}
	require.True(t, json.Valid(got), "what comes back is valid JSON\n%s", got)
	var after map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(got, &after))
	lit, err := json.Marshal(model)
	require.NoError(t, err)

	if path == "" {
		if m, ok := before["model"]; ok && isJSONString(m) {
			assert.JSONEq(t, string(lit), string(after["model"]), "the model is the client's")
			before["model"], after["model"] = nil, nil
		}
		require.Equal(t, before, after, "every other field is the same bytes")
		return
	}
	if m := before[path]; m == nil || !isJSONObject(m) {
		require.Equal(t, body, got, "no object at the path: the body as it went in")
		return
	}
	var objBefore, objAfter map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(before[path], &objBefore))
	require.NoError(t, json.Unmarshal(after[path], &objAfter))
	if m, ok := objBefore["model"]; ok && isJSONString(m) {
		assert.JSONEq(t, string(lit), string(objAfter["model"]), "the response's model is the client's")
	}
	delete(objBefore, "model")
	delete(objAfter, "model")
	require.Equal(t, objBefore, objAfter, "every other field of the response is the same bytes")
	delete(before, path)
	delete(after, path)
	require.Equal(t, before, after, "every other field of the event is the same bytes")
}

func isJSONString(raw json.RawMessage) bool {
	var s string
	return len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil
}

func isJSONObject(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	return len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &m) == nil
}

// repeatedField reports whether the body's top-level object names a field more
// than once. It reads the body token by token, as the rename does not care
// which of a repeated field a map would keep.
func repeatedField(body []byte, field string) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if tok == field {
			if seen {
				return true
			}
			seen = true
		}
		if err := skipTestValue(dec); err != nil {
			return false
		}
	}
	return false
}

// skipTestValue consumes exactly one JSON value.
func skipTestValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if _, ok := tok.(json.Delim); !ok {
		return nil // a scalar
	}
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

// FuzzResponsesAnswerForClient holds the answer rename to its contract on any
// input (see checkRenamedOnly).
func FuzzResponsesAnswerForClient(f *testing.F) {
	f.Add([]byte(`{"id":"resp_1","model":"upstream","output":[]}`), "alias")
	f.Add([]byte(`{"model":"alias","response":{"model":"x"}}`), "alias")
	f.Add([]byte(`{"model":"a","model":"b"}`), "alias")
	f.Add([]byte(`{"model":null}`), "alias")
	f.Add([]byte(`[{"model":"upstream"}]`), "alias")
	f.Add([]byte(`{"model":"upstream"} x`), "alias")
	f.Add([]byte(`{"model":"upstream"}`), `al"<>ias`)
	f.Fuzz(func(t *testing.T, body []byte, model string) {
		checkRenamedOnly(t, body, ResponsesAnswerForClient(body, model), model, "")
	})
}

// FuzzResponsesEventForClient holds the event rename to its contract on any
// input (see checkRenamedOnly).
func FuzzResponsesEventForClient(f *testing.F) {
	f.Add([]byte(`{"type":"response.created","response":{"id":"r","model":"upstream"}}`), "alias")
	f.Add([]byte(`{"type":"response.output_text.delta","delta":"a"}`), "alias")
	f.Add([]byte(`{"response":{"model":"up"},"response":{"model":"up2"}}`), "alias")
	f.Add([]byte(`{"response":"upstream"}`), "alias")
	f.Add([]byte(`{"model":"up","response":{"metadata":{"model":"x"}}}`), "alias")
	f.Add([]byte(`{"response":{"model":"upstream"} x`), "alias")
	f.Fuzz(func(t *testing.T, body []byte, model string) {
		checkRenamedOnly(t, body, ResponsesEventForClient(body, model), model, "response")
	})
}
