package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesAmbiguousKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want string // the field named in the refusal; "" when the body is unambiguous
	}{
		{"an ordinary body", `{"model":"m","input":"hi","stream":true}`, ""},
		{"a field given twice", `{"model":"m","input":"hi","model":"n"}`, "model"},
		{"the same field in another case", `{"model":"m","Model":"n","input":"hi"}`, "Model"},
		{"in upper case", `{"model":"m","MODEL":"n"}`, "MODEL"},
		{"through an escaped key", `{"model":"m","\u006dodel":"n"}`, "model"},
		{"the stream flag", `{"model":"m","stream":false,"Stream":true}`, "Stream"},
		{"the previous response id", `{"model":"m","previous_response_id":"resp_1","Previous_response_id":""}`, "Previous_response_id"},
		{"inside an input item", `{"model":"m","input":[{"role":"user","content":"a","Content":"b"}]}`, "input[].Content"},
		{"inside a content part", `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"a","Text":"b"}]}]}`, "input[].content[].Text"},
		{"inside a tool", `{"model":"m","tools":[{"type":"function","name":"a","Name":"b"}]}`, "tools[].Name"},
		{"inside the chat-shaped function object", `{"model":"m","tools":[{"type":"function","function":{"name":"a","NAME":"b"}}]}`, "tools[].function.NAME"},

		{"values are not compared, only field names", `{"model":"m","input":"Model Model model"}`, ""},
		{"a field the gateway reads, alone but in another case", `{"model":"m","INSTRUCTIONS":"x"}`, "INSTRUCTIONS"},
		{"a field the gateway does not read, in any case at all", `{"model":"m","input":"hi","X-Title":"a"}`, ""},
		{"two case-distinct properties of a tool schema are two properties", `{"model":"m","tools":[{"type":"function","parameters":{"properties":{"Name":{"type":"string"},"name":{"type":"string"}}}}]}`, ""},
		{"ditto in the metadata and in tool_choice", `{"model":"m","metadata":{"ID":1,"id":2},"tool_choice":{"Type":"function","type":"function"}}`, ""},
		{"a tool schema nested deeply", `{"model":"m","tools":[{"type":"function","parameters":` + `{"a":[[{"b":[[{"c":1,"C":2}]]]}]]}` + `}]}`, ""},
		{"a part's own nested JSON is free", `{"model":"m","input":[{"role":"user","content":[{"type":"input_file","extra":{"Key":1,"key":2}}]}]}`, ""},
		{"not an object", `[{"a":1}]`, ""},
		{"not JSON", `not json`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			field, ambiguous := responsesAmbiguousKey([]byte(tt.body))
			if tt.want == "" {
				assert.False(t, ambiguous, "field %q", field)
				return
			}
			require.True(t, ambiguous)
			assert.Equal(t, tt.want, field)
		})
	}
}

// The scanner follows the document with its own depth counter rather than
// the call stack, so a schema nested as deeply as JSON allows is skipped
// without growing the stack.
func TestResponsesAmbiguousKey_DeepJSONIsSkippedWithoutRecursing(t *testing.T) {
	t.Parallel()
	const depth = 20000
	body := `{"model":"m","tools":[{"type":"function","parameters":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `}]}`
	field, ambiguous := responsesAmbiguousKey([]byte(body))
	assert.False(t, ambiguous, "field %q", field)
}

// On the passthrough route the gateway checks one reading of the body and
// the upstream may run another, so a repeated or case-variant field is
// refused before anything is sent. (A translation rebuilds the body from
// what the gateway read, so there the same body is simply served.)
func TestResponsesPassthrough_RefusesAmbiguousFields(t *testing.T) {
	const doubled = `{"model":"other-model","Model":"test-model","input":"hi"}`
	up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","object":"response","output":[]}`}}}

	f := newResponsesShapeFixture(t, passthrough, up)
	w := f.post(t, doubled)
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	body := responsesErrorOf(t, w)
	assert.Equal(t, "invalid_request_error", body["code"])
	assert.Equal(t, "Model", body["param"])
	assert.Equal(t, int64(0), up.calls.Load(), "nothing reaches the upstream")
	assertRefusedRow(t, waitForUsageRows(t, f.db, 1)[0], "request")

	translated := &responses3BCapturingProvider{}
	f = newResponsesShapeFixture(t, ``, translated)
	w = f.post(t, doubled)
	assert.Equal(t, http.StatusOK, w.Code, "a translation rebuilds the body: body=%s", w.Body.String())
}

func TestResponsesPassthrough_FreeschemaFieldsAreLeftAlone(t *testing.T) {
	const legit = `{"model":"test-model","input":"hi","metadata":{"ID":1,"id":2},` +
		`"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"Name":{"type":"string"},"name":{"type":"string"}}}}]}`
	up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","object":"response","output":[]}`}}}
	f := newResponsesShapeFixture(t, passthrough, up)

	w := f.post(t, legit)
	assert.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, int64(1), up.calls.Load())
}

// A field spelled unlike the API spells it folds onto a field the gateway
// reads: the gateway acts on it, an upstream that matches names strictly does
// not see it. Which side reads what decides what the request does — a store
// turned off, a stream, an output cap — so it is refused like a repeated one,
// and the refusal says which.
func TestResponsesFieldIssue_Spelling(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		body       string
		field      string
		misspelled bool
	}{
		{"the store flag, capitalized", `{"model":"m","input":"hi","Store":false}`, "Store", true},
		{"the store flag, in upper case", `{"model":"m","input":"hi","STORE":true}`, "STORE", true},
		{"the store flag, with a long s", `{"model":"m","input":"hi","ſtore":false}`, "ſtore", true},
		{"the stream flag, capitalized", `{"model":"m","input":"hi","Stream":true}`, "Stream", true},
		{"the output cap, with a long s", `{"model":"m","input":"hi","max_output_tokenſ":10}`, "max_output_tokenſ", true},
		{"tools, capitalized — and what sits inside is not even descended into", `{"model":"m","input":"hi","Tools":[{"type":"web_search_preview","Type":"function"}]}`, "Tools", true},
		{"input, capitalized", `{"model":"m","Input":[{"file_id":"file-op-1","FILE_ID":""}]}`, "Input", true},
		{"an image part's url, in another case", `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","Image_Url":"https://x"}]}]}`, "input[].content[].Image_Url", true},
		{"a file part, in another case", `{"model":"m","input":[{"role":"user","content":[{"type":"input_file","File":{}}]}]}`, "input[].content[].File", true},
		{"a function's name inside a tool, in another case", `{"model":"m","input":"hi","tools":[{"type":"function","function":{"Name":"f"}}]}`, "tools[].function.Name", true},
		{"the service tier, which the gateway bills by", `{"model":"m","input":"hi","Service_Tier":"flex"}`, "Service_Tier", true},
		{"a part's text, in another case — the first one met is the one named", `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","Text":"a","TEXT":"b"}]}]}`, "input[].content[].Text", true},
		{"a repeated field, spelled alike", `{"model":"m","input":"hi","store":false,"store":true}`, "store", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			issue, found := responsesFieldIssueOf([]byte(tt.body))
			require.True(t, found)
			assert.Equal(t, tt.field, issue.field)
			assert.Equal(t, tt.misspelled, issue.misspelled)
		})
	}
	for _, body := range []string{
		`{"model":"m","input":"hi","store":false,"stream":true,"service_tier":"flex","stream_options":{"include_usage":true}}`,
		`{"model":"m","input":"hi","metadata":{"userId":"u","UserId":"v"},"tool_choice":{"Function":{"name":"f"}}}`,
		`{"model":"m","input":"hi","tools":[{"type":"function","parameters":{"Name":{"type":"string"},"NAME":{"type":"string"}}}]}`,
		// The gateway reads no "type" or "name" of the body itself: a vendor's
		// extension spelled that way there is free, like any other it does not read.
		`{"model":"m","input":"hi","Name":"a","Type":"b","Text":"c","X-Title":"d"}`,
	} {
		if issue, found := responsesFieldIssueOf([]byte(body)); found {
			t.Errorf("%s: refused %q, which both sides read alike", body, issue.field)
		}
	}
}
