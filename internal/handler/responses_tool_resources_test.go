package handler

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A built-in tool works on the operator's storage: file_search searches the
// vector stores the request names, code_interpreter keeps its files in the
// containers it names. Allowing the tool lets the client name any of the
// account's — unless the mapping lists what it releases, and then only those.
func TestResponses_BuiltinToolResources(t *testing.T) {
	t.Parallel()
	const both = `"supports_responses":true,"responses_builtin_tools":["file_search","code_interpreter"]`
	// A function tool, a file_search over one vector store, a code_interpreter
	// reusing one container (named by a single string).
	body := func(store, container string) string {
		return `{"model":"test-model","input":"find it","tools":[` +
			`{"type":"function","name":"lookup","description":"d","parameters":{"type":"object","properties":{}}},` +
			`{"type":"file_search","` + store + `":["vs_mine"]},` +
			`{"type":"code_interpreter","` + container + `":"cntr_other"}]}`
	}
	for _, tc := range []struct {
		name, extra, body, refused string
	}{
		{"no list: the tool is allowed as a whole", `{` + both + `}`, body("vector_store_ids", "container_ids"), ""},
		{"a list: only what it names is released", `{` + both + `,"responses_builtin_tool_resources":["vs_mine","cntr_other"]}`, body("vector_store_ids", "container_ids"), ""},
		{"a list: a container it does not name is refused", `{` + both + `,"responses_builtin_tool_resources":["vs_mine"]}`, body("vector_store_ids", "container_ids"), `tool "code_interpreter" names the resource "cntr_other", which this model does not release to clients`},
		{"a list: a vector store it does not name is refused", `{` + both + `,"responses_builtin_tool_resources":["cntr_other"]}`, body("vector_store_ids", "container_ids"), `tool "file_search" names the resource "vs_mine", which this model does not release to clients`},
		{"the field spelled in another case is read the same", `{` + both + `,"responses_builtin_tool_resources":["cntr_other"]}`, body("Vector_Store_IDs", "CONTAINER_IDS"), `tool "file_search" names the resource "vs_mine", which this model does not release to clients`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prov := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","output":[]}`}}}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: prov.Name(), prov: prov, weight: 1, extra: tc.extra})

			w := f.postBody(t, tc.body)
			if tc.refused == "" {
				f.row(t, 1)
				require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
				assert.Equal(t, int64(1), prov.calls.Load(), "the upstream is asked to run it")
				return
			}
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			err := responsesErrorOf(t, w)
			assert.Equal(t, "invalid_request_error", err["code"])
			assert.Equal(t, "tools", err["param"])
			assert.Contains(t, err["message"], tc.refused)
			assert.Equal(t, int64(0), prov.calls.Load(), "refused before anything reaches an upstream")
			assertRefusedRow(t, f.row(t, 1)[0], "admission")
		})
	}
}

func TestResponsesToolResources(t *testing.T) {
	t.Parallel()
	tools := func(s string) string { return `{"model":"m","tools":` + s + `}` }
	for raw, want := range map[string][][2]string{
		tools(`[{"type":"file_search","vector_store_ids":["vs_1","vs_2"]},{"type":"code_interpreter","container_ids":["cntr_1"]}]`): {{"file_search", "vs_1"}, {"file_search", "vs_2"}, {"code_interpreter", "cntr_1"}},
		tools(`[{"type":"file_search","Vector_Store_IDs":"vs_x","VECTOR_STORE_IDS":["vs_y",""]}]`):                                  {{"file_search", "vs_y"}, {"file_search", "vs_x"}}, // sorted by field name: the uppercase-list first, then the folded single
		tools(`[{"type":"function","name":"f","parameters":{"type":"object","vector_store_ids":["inside-a-schema"]}}]`):             nil,
		tools(`["not an object",17,null,{"type":"web_search"}]`):                                                                    nil,
		tools(`{"type":"file_search","vector_store_ids":["vs_z"]}`):                                                                 nil,
		tools(`"file_search"`): nil,
	} {
		assert.Equal(t, want, responsesToolResources([]byte(raw)), raw)
	}
	assert.Nil(t, responsesToolResources([]byte(`not json`)))
}
