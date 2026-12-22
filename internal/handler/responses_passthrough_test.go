package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The passthrough sends the request under the operator's upstream credential.
// What that credential can reach beyond the model — built-in tools, stored
// state, files and conversations of the operator's account — is admitted on
// purpose, never by omission.

func TestResponsesAdmit(t *testing.T) {
	t.Parallel()
	passthroughRoute := func(extra string) *routerpkg.RouteResult {
		return &routerpkg.RouteResult{Provider: &responsesScriptedProvider{name: "raw"}, ProviderModel: "m", ExtraConfig: json.RawMessage(extra)}
	}
	translatedRoute := func() *routerpkg.RouteResult {
		return &routerpkg.RouteResult{Provider: &verdictProvider{name: "translated"}, ProviderModel: "m"}
	}
	const allowsSearch = `{"supports_responses":true,"responses_builtin_tools":["web_search"]}`
	const noStore = `{"supports_responses":true,"responses_store":false}`
	request := func(input string, store *bool, tools ...string) *domain.ResponsesRequest {
		req := &domain.ResponsesRequest{Input: json.RawMessage(input), Store: store}
		for _, typ := range tools {
			req.Tools = append(req.Tools, domain.ResponsesTool{Type: typ, Name: "n"})
		}
		return req
	}
	yes, no := true, false
	const body = `{"model":"m","input":"hi"}`

	for _, tc := range []struct {
		name    string
		req     *domain.ResponsesRequest
		body    string
		routes  []*routerpkg.RouteResult
		kept    int
		refusal string // the param the refusal names
		message string
	}{
		{"function tools go anywhere", request(`"hi"`, nil, "function"), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough), translatedRoute()}, 2, "", ""},
		{"a tool without a type reads as a function tool", request(`"hi"`, nil, ""), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough), translatedRoute()}, 2, "", ""},
		{"a built-in tool is not allowed by default", request(`"hi"`, nil, "web_search"), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "tools", `tool type "web_search" is not allowed on this model`},
		{"until the mapping allows it", request(`"hi"`, nil, "web_search"), body,
			[]*routerpkg.RouteResult{passthroughRoute(allowsSearch)}, 1, "", ""},
		{"a translation cannot serve one", request(`"hi"`, nil, "web_search"), body,
			[]*routerpkg.RouteResult{translatedRoute()}, 0, "tools", "cannot be served by this model"},
		{"nor rescue a passthrough that does not allow it", request(`"hi"`, nil, "web_search"), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough), translatedRoute()}, 0, "tools", ""},
		{"the route that can carry it serves", request(`"hi"`, nil, "web_search"), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough), passthroughRoute(allowsSearch)}, 1, "", ""},
		{"stored state off: the API's default is refused", request(`"hi"`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(noStore)}, 0, "store", "send the request with store:false"},
		{"stored state off: store:false passes", request(`"hi"`, &no), body,
			[]*routerpkg.RouteResult{passthroughRoute(noStore)}, 1, "", ""},
		{"stored state off on one route only", request(`"hi"`, &yes), body,
			[]*routerpkg.RouteResult{passthroughRoute(noStore), passthroughRoute(passthrough)}, 1, "", ""},
		{"stored state is not a translation's to keep", request(`"hi"`, &yes), body,
			[]*routerpkg.RouteResult{translatedRoute()}, 1, "", ""},
		{"a conversation", request(`"hi"`, nil), `{"model":"m","input":"hi","conversation":"conv_1"}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough), translatedRoute()}, 0, "conversation", "issues no conversations"},
		{"a file by id as an input item", request(`[{"type":"input_file","file_id":"file-1"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "file_id is not supported"},
		{"a file by id inside a message", request(`[{"role":"user","content":[{"type":"input_image","file_id":"file-1"}]}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "file_id is not supported"},
		{"a file sent inline", request(`[{"role":"user","content":[{"type":"input_file","file_data":"data:text/plain;base64,aGk=","filename":"a.txt"}]}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 1, "", ""},
		{"a bare string", request(`"hi"`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 1, "", ""},
		{"a prompt object of the operator's account", request(`"hi"`, nil), `{"model":"m","input":"hi","prompt":{"type":"prompt","id":"pmpt_1"}}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "prompt", "prompt is not supported"},
		{"an obfuscated stream, which the gateway cannot check", request(`"hi"`, nil), `{"model":"m","input":"hi","stream":true,"stream_options":{"include_obfuscation":true}}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "stream_options.include_obfuscation", "cannot check an obfuscated stream"},
		{"the flag asked for as a string", request(`"hi"`, nil), `{"model":"m","input":"hi","stream_options":{"include_obfuscation":"true"}}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "stream_options.include_obfuscation", ""},
		{"the flag in another case", request(`"hi"`, nil), `{"model":"m","input":"hi","stream_options":{"Include_Obfuscation":true}}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "stream_options.include_obfuscation", ""},
		{"the flag denied and then asked for", request(`"hi"`, nil), `{"model":"m","input":"hi","stream_options":{"include_obfuscation":false,"include_obfuscation":true}}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "stream_options.include_obfuscation", ""},
		{"the flag off", request(`"hi"`, nil), `{"model":"m","input":"hi","stream_options":{"include_obfuscation":false}}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 1, "", ""},
		{"a conversation set to null, which names nothing", request(`"hi"`, nil), `{"model":"m","input":"hi","conversation":null,"prompt":null}`,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 1, "", ""},
		{"an input that is neither a string nor an array", request(`{"role":"user","content":"hi"}`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "must be a string or an array"},
		{"a file by id inside a tool's output, two levels down", request(`[{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","file_id":"file-op-1"}]}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "file_id is not supported"},
		{"a file by id in a part that has it empty first", request(`[{"role":"user","content":[{"type":"input_file","file_id":""},{"type":"input_file","file_id":"file-op-1"}]}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "file_id is not supported"},
		{"a file by id named last, after an empty one", request(`[{"role":"user","content":[{"type":"input_file","file_id":"","file_id":"file-op-1"}]}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "file_id is not supported"},
		// Below the parts of a message the field scanner does not go, and a
		// decoder that folds names reads what the gateway reads.
		{"a file by id, its field in another case, two levels down", request(`[{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","File_ID":"file-op-1"}]}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "file_id is not supported"},
		{"an item by reference", request(`[{"type":"item_reference","id":"msg_1"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "item_reference is not supported"},
		{"an item by reference, its type in another case", request(`[{"Type":"ITEM_REFERENCE","ID":"msg_1"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "item_reference is not supported"},
		{"an item that says message first and item_reference last", request(`[{"type":"message","type":"item_reference","id":"msg_1"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "item_reference is not supported"},
		{"an item that says item_reference first and message last", request(`[{"type":"item_reference","type":"message","id":"msg_1"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 0, "input", "item_reference is not supported"},
		{"a tool's output that names no file", request(`[{"type":"function_call_output","call_id":"c","output":"18C"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 1, "", ""},
		{"a tool call whose argument text mentions a file", request(`[{"type":"function_call","call_id":"c","name":"read","arguments":"{\"file_id\":\"file-1\"}"}]`, nil), body,
			[]*routerpkg.RouteResult{passthroughRoute(passthrough)}, 1, "", ""},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &ResponsesHandler{}
			kept, refusal := h.responsesAdmit(responsesTestContext(), tc.req, []byte(tc.body), tc.routes)
			if tc.refusal == "" {
				assert.Nil(t, refusal)
				assert.Len(t, kept, tc.kept)
				return
			}
			require.NotNil(t, refusal)
			assert.Nil(t, kept)
			assert.Equal(t, tc.refusal, refusal.param)
			assert.Contains(t, refusal.message, tc.message)
		})
	}
}

func responsesTestContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c
}

// A key spelled unlike the API spells it is read by the gateway as the field
// it folds onto, and by an upstream that matches names strictly as no field
// at all. The two then act on different requests: the gateway admitted a
// built-in tool it never saw and a store it had turned off, and streamed what
// the upstream sent as a plain answer.
// (Not parallel: its cases build fixtures on the shared in-memory database.)
func TestResponses_KeysSpelledUnlikeTheAPI(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		extra string
		param string
	}{
		{"a built-in tool behind a capitalized tools, with a repeated type", `{"model":"test-model","input":"hello","Tools":[{"type":"web_search_preview","Type":"function"}]}`, passthrough, "Tools"},
		{"a file behind a capitalized input, with a repeated file_id", `{"model":"test-model","Input":[{"role":"user","content":[{"type":"input_file","file_id":"file-op-1","File_ID":""}]}]}`, passthrough, "Input"},
		{"Store, on a mapping that turned storing off", `{"model":"test-model","input":"hello","Store":false}`, `{"supports_responses":true,"responses_store":false}`, "Store"},
		{"STORE, on a mapping that turned storing off", `{"model":"test-model","input":"hello","STORE":false}`, `{"supports_responses":true,"responses_store":false}`, "STORE"},
		{"Store with a long s, which reads as store", `{"model":"test-model","input":"hello","ſtore":false}`, `{"supports_responses":true,"responses_store":false}`, "ſtore"},
		{"Stream, which sends the request as a stream", `{"model":"test-model","input":"hello","Stream":true}`, passthrough, "Stream"},
		{"max_output_tokens with a long s, which reads as the output cap", `{"model":"test-model","input":"hello","max_output_tokenſ":10}`, passthrough, "max_output_tokenſ"},
		{"TOOLS, which reads as tools", `{"model":"test-model","input":"hello","TOOLS":[]}`, passthrough, "TOOLS"},
		{"Service_Tier, which the gateway bills by", `{"model":"test-model","input":"hello","Service_Tier":"flex"}`, passthrough, "Service_Tier"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			up := &responsesScriptedProvider{name: "raw"}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: tc.extra})

			w := f.postBody(t, tc.body)
			assert.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			err := responsesErrorOf(t, w)
			assert.Equal(t, "invalid_request_error", err["code"])
			assert.Equal(t, tc.param, err["param"])
			assert.Contains(t, err["message"], "is not spelled as the API spells it")
			assert.Equal(t, int64(0), up.calls.Load(), "nothing reaches an upstream")
			assertRefusedRow(t, f.row(t, 1)[0], "request")
		})
	}
	// A field the gateway does not read is free to be spelled any way: the
	// upstream sees what the gateway saw.
	t.Run("a vendor extension in another case is not a known field", func(t *testing.T) {
		t.Parallel()
		if issue, found := responsesFieldIssueOf([]byte(`{"model":"m","input":"hi","X-Title":"a","metadata":{"userId":"u"}}`)); found {
			t.Fatalf("refused %q, which reads the same to both sides", issue.field)
		}
	})
}

// assertRefusedRow is the usage row of a request the gateway refused before
// dispatch: filed under the model, typed as the request's own doing, naming
// no route — it never reached one.
func assertRefusedRow(t *testing.T, row model.UsageLog, stage string) {
	t.Helper()
	assert.Equal(t, "test-model", row.ModelRequested, "the row names the model")
	assert.Equal(t, 400, row.StatusCode)
	assert.Equal(t, "invalid_request_error", row.ErrorType, "not a provider failure")
	require.NotNil(t, row.ErrorStage)
	assert.Equal(t, stage, *row.ErrorStage)
	assert.Nil(t, row.ProviderID, "no route was asked")
	assert.Nil(t, row.UpstreamStatus, "no upstream answered")
}

// A request refused for what it asks of the upstream's credential is filed
// like one refused for its shape. The usage middleware's fallback row would
// have named no model and said only "bad_request".
func TestResponses_RefusedRequestsAreFiled(t *testing.T) {
	t.Run("a reference to the operator's account: stage admission", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw"}
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})
		w := f.postBody(t, `{"model":"test-model","input":"hi","prompt":{"type":"prompt","id":"pmpt_someone_elses"}}`)
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		rows := f.row(t, 1)
		require.Len(t, rows, 1, "exactly one row: the handler's, not the middleware fallback's as well")
		assertRefusedRow(t, rows[0], "admission")
		assert.Equal(t, int64(0), up.calls.Load())
	})
	t.Run("a built-in tool the mapping does not allow: stage admission", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw"}
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})
		w := f.postBody(t, responsesSearchBody)
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assertRefusedRow(t, f.row(t, 1)[0], "admission")
		assert.Equal(t, int64(0), up.calls.Load())
	})
	t.Run("a background turn: stage request", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw"}
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})
		w := f.postBody(t, `{"model":"test-model","input":"hi","background":true}`)
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assertRefusedRow(t, f.row(t, 1)[0], "request")
		assert.Equal(t, int64(0), up.calls.Load())
	})
}

const responsesSearchBody = `{"model":"test-model","input":"hi","tools":[{"type":"web_search"},{"type":"function","name":"f","parameters":{"type":"object"}}]}`

// A built-in tool reaches an upstream only where the mapping allows it. On a
// translation it used to be dropped without a word — the client waited for a
// tool call that was never going to come.
func TestResponses_BuiltinToolIsAdmittedNotDropped(t *testing.T) {
	for _, tc := range []struct {
		name     string
		extra    string
		provider func() provider.Provider
		served   bool
		message  string
	}{
		{"passthrough refuses it by default", passthrough, func() provider.Provider { return &responsesScriptedProvider{name: "raw"} }, false, "not allowed on this model"},
		{"passthrough serves it once allowed", `{"supports_responses":true,"responses_builtin_tools":["web_search"]}`, func() provider.Provider {
			return &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","output":[]}`}}}
		}, true, ""},
		{"a translation cannot serve it", ``, func() provider.Provider { return &verdictProvider{name: "translated"} }, false, "cannot be served by this model"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			prov := tc.provider()
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: prov.Name(), prov: prov, weight: 1, extra: tc.extra})

			w := f.postBody(t, responsesSearchBody)
			calls := int64(0)
			switch p := prov.(type) {
			case *responsesScriptedProvider:
				calls = p.calls.Load()
			case *verdictProvider:
				calls = p.calls.Load()
			}
			if tc.served {
				f.row(t, 1)
				require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
				assert.Equal(t, int64(1), calls, "the upstream is asked to run it")
				return
			}
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			err := responsesErrorOf(t, w)
			assert.Equal(t, "invalid_request_error", err["code"])
			assert.Equal(t, "tools", err["param"])
			assert.Contains(t, err["message"], tc.message)
			assert.Equal(t, int64(0), calls, "refused before anything reaches an upstream")
			assertRefusedRow(t, f.row(t, 1)[0], "admission")
		})
	}
}

// Stored responses are the API's default. A mapping that turns them off
// admits only requests that say store:false.
func TestResponses_StoredResponsesCanBeTurnedOff(t *testing.T) {
	up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","output":[]}`}}}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true,"responses_store":false}`})

	w := f.postBody(t, `{"model":"test-model","input":"hi"}`)
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	err := responsesErrorOf(t, w)
	assert.Equal(t, "store", err["param"])
	assert.Equal(t, int64(0), up.calls.Load())
	assertRefusedRow(t, f.row(t, 1)[0], "admission")

	w = f.postBody(t, `{"model":"test-model","input":"hi","store":false}`)
	f.row(t, 2)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, int64(1), up.calls.Load())
}

// responsesIssuingProvider is a passthrough upstream that answers each call
// with a response of a fresh id — a JSON body, or a stream when asked for one.
type responsesIssuingProvider struct {
	name  string
	calls atomic.Int64
	last  atomic.Value // the id of the response it issued last
}

func (p *responsesIssuingProvider) ResponsesWithHeader(_ context.Context, body []byte, _ string) (io.ReadCloser, int, http.Header, error) {
	id := fmt.Sprintf("%s-%d", p.name, p.calls.Add(1))
	p.last.Store(id)
	const item = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
	const usage = `"usage":{"input_tokens":3,"output_tokens":1}`
	if strings.Contains(string(body), `"stream":true`) {
		sse := "event: response.created\ndata: " + fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id) + "\n\n" +
			"event: response.completed\ndata: " + fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[%s],%s}}`, id, item, usage) + "\n\n"
		return io.NopCloser(strings.NewReader(sse)), http.StatusOK, nil, nil
	}
	return io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":%q,"status":"completed","output":[%s],%s}`, id, item, usage))), http.StatusOK, nil, nil
}

func (p *responsesIssuingProvider) Responses(ctx context.Context, body []byte, key string) (io.ReadCloser, int, error) {
	rc, status, _, err := p.ResponsesWithHeader(ctx, body, key)
	return rc, status, err
}

func (p *responsesIssuingProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, errResponsesNoStreamRoute
}

func (p *responsesIssuingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, errResponsesNoStreamRoute
}

func (p *responsesIssuingProvider) Name() string { return p.name }

func (p *responsesIssuingProvider) issued() string {
	id, _ := p.last.Load().(string)
	return id
}

var (
	_ provider.Provider                = (*responsesIssuingProvider)(nil)
	_ provider.ResponsesProvider       = (*responsesIssuingProvider)(nil)
	_ provider.ResponsesHeaderProvider = (*responsesIssuingProvider)(nil)
)

// responsesContinuationFixture serves /v1/responses over two passthrough
// upstreams, with the Redis-backed record of who was issued what. The API key
// of a request is whichever the test last set.
type responsesContinuationFixture struct {
	h    *ResponsesHandler
	db   *gorm.DB
	key  *model.APIKey
	a    *responsesIssuingProvider
	b    *responsesIssuingProvider
	rows int
}

func newResponsesContinuationFixture(t *testing.T) *responsesContinuationFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	f := &responsesContinuationFixture{db: db, key: &model.APIKey{ID: 7}}
	f.a = &responsesIssuingProvider{name: "raw-a"}
	f.b = &responsesIssuingProvider{name: "raw-b"}
	f.h = NewResponsesHandler(newResponsesRefusalResolver(t,
		responsesRouteSpec{name: f.a.name, prov: f.a, weight: 1, extra: passthrough},
		responsesRouteSpec{name: f.b.name, prov: f.b, extra: passthrough},
	), svc, nil, routerpkg.NewSessionAffinity(rdb), nil, nil, nil)
	return f
}

// post sends body as keyID and waits for the request's usage row.
func (f *responsesContinuationFixture) post(t *testing.T, keyID int64, body string) (*httptest.ResponseRecorder, []model.UsageLog) {
	t.Helper()
	f.key.ID = keyID
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", f.key) })
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	f.rows++
	// The row is filed before the next request: a writer cut off by a later
	// request reads as a lost ledger row.
	rows := waitForUsageRows(t, f.db, f.rows)
	return w, rows
}

// A continuation is served only to the key the response was handed to, by
// the upstream that holds the stored state. The state lives under the
// operator's credential, and an id is all it takes to read a conversation by.
func TestResponses_ContinuationOnlyForTheKeyItWasIssuedTo(t *testing.T) {
	f := newResponsesContinuationFixture(t)
	continueWith := func(id string) string {
		return fmt.Sprintf(`{"model":"test-model","input":"and?","previous_response_id":%q}`, id)
	}

	// Key 7 is issued a response.
	w, _ := f.post(t, 7, `{"model":"test-model","input":"hi"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	issued := f.a.issued()
	require.NotEmpty(t, issued)
	assert.Equal(t, int64(1), f.a.calls.Load())

	// Another key cannot continue it, and no upstream is asked.
	w, rows := f.post(t, 8, continueWith(issued))
	require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
	err := responsesErrorOf(t, w)
	assert.Equal(t, "previous_response_not_found", err["code"])
	assert.Equal(t, "previous_response_id", err["param"])
	assert.Equal(t, int64(1), f.a.calls.Load(), "no upstream is asked")
	assert.Equal(t, int64(0), f.b.calls.Load())
	require.NotEmpty(t, rows)
	denied := rows[len(rows)-1]
	assert.Equal(t, 404, denied.StatusCode)
	assert.Equal(t, "forbidden", denied.ErrorType, "filed as the refusal it is")
	require.NotNil(t, denied.ErrorStage)
	assert.Equal(t, "request", *denied.ErrorStage)

	// Nor can an id this gateway never issued — whoever sends it.
	w, _ = f.post(t, 7, continueWith("resp_never_issued"))
	require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, int64(1), f.a.calls.Load())
	assert.Equal(t, int64(0), f.b.calls.Load())

	// The key it was issued to can — on the upstream that issued it, not the
	// one routing would have picked first.
	f.h.session.BindResponse(context.Background(), "resp_elsewhere", f.b.name, 7)
	w, _ = f.post(t, 7, continueWith("resp_elsewhere"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, int64(1), f.b.calls.Load(), "pinned to the upstream that holds the state")
	assert.Equal(t, int64(1), f.a.calls.Load())

	// The issuing key can continue its own.
	w, _ = f.post(t, 7, continueWith(issued))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, int64(2), f.a.calls.Load())

	// A response issued over a stream is recorded the same way.
	w, _ = f.post(t, 7, `{"model":"test-model","input":"hi","stream":true}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "response.completed")
	streamed := f.a.issued()
	require.NotEqual(t, issued, streamed)
	w, _ = f.post(t, 8, continueWith(streamed))
	require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
	w, _ = f.post(t, 7, continueWith(streamed))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
}

// Without Redis there is no record to check against: a continuation is
// served as before rather than refused wholesale.
func TestResponses_ContinuationWithoutAStore(t *testing.T) {
	up := &responsesIssuingProvider{name: "raw"}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})

	w := f.postBody(t, `{"model":"test-model","input":"hi","previous_response_id":"resp_unrecorded"}`)
	f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, int64(1), up.calls.Load())
}

// A second fixture for the passthrough checks that need two API keys or a
// health tracker the test can read: one passthrough route behind "test-model".
type responsesRawFixture struct {
	h        *ResponsesHandler
	db       *gorm.DB
	health   *provider.HealthTracker
	key      *model.APIKey
	provider *responsesScriptedProvider
}

func newResponsesRawFixture(t *testing.T, extra string, answers ...responsesAnswer) *responsesRawFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	f := &responsesRawFixture{db: db, health: provider.NewHealthTracker(), key: &model.APIKey{ID: 7}}
	f.provider = &responsesScriptedProvider{name: "raw", answers: answers}
	if len(f.provider.answers) == 0 {
		f.provider.answers = []responsesAnswer{{status: 200, body: `{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}`}}
	}
	reg := provider.NewRegistry()
	reg.Register(f.provider.name, f.provider)
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{"test-model": {{
		ID: 1, ProviderModel: "raw-model", Weight: 1, Status: 1, ExtraConfig: datatypes.JSON(extra),
		Provider: model.Provider{ID: 1, Name: f.provider.name, Status: 1},
	}}}}
	resolver := routerpkg.NewResolver(reg, repo, f.health, map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}}, nil, nil, nil, nil)
	f.h = NewResponsesHandler(resolver, svc, nil, routerpkg.NewSessionAffinity(rdb), nil, nil, nil)
	return f
}

func (f *responsesRawFixture) post(t *testing.T, keyID int64, body string) *httptest.ResponseRecorder {
	t.Helper()
	f.key.ID = keyID
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", f.key) })
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

const responsesReasoningAnswer = `{"id":"resp_9","status":"completed","output":[` +
	`{"type":"reasoning","id":"rs_9","summary":[],"encrypted_content":"opaque"},` +
	`{"type":"message","id":"msg_9","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}`

// A reasoning item sent back by its id alone makes the upstream fetch what it
// stored for whoever it was issued to — the same reference by id a
// continuation is. So it is held to the same rule: issued to this key.
func TestResponses_ReplayedReasoningItemIsHeldToItsKey(t *testing.T) {
	f := newResponsesRawFixture(t, passthrough, responsesAnswer{status: 200, body: responsesReasoningAnswer})
	const replay = `{"model":"test-model","input":[{"type":"reasoning","id":"rs_9","summary":[]}],"store":false}`
	f.provider.respond = nil

	w := f.post(t, 7, `{"model":"test-model","input":"hello"}`)
	f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	calls := f.provider.calls.Load()
	w = f.post(t, 8, replay)
	assert.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	err := responsesErrorOf(t, w)
	assert.Equal(t, "input", err["param"])
	assert.Contains(t, err["message"], "rs_9", "the item is named")
	assert.Equal(t, calls, f.provider.calls.Load(), "nothing reaches the upstream")
	assertRefusedRow(t, f.row(t, 2)[1], "admission")

	w = f.post(t, 7, replay)
	f.row(t, 3)
	assert.Equal(t, http.StatusOK, w.Code, "the key the item was issued to replays it; body=%s", w.Body.String())
	assert.Equal(t, calls+1, f.provider.calls.Load())

	// An item that carries its own encrypted content needs no lookup.
	w = f.post(t, 8, `{"model":"test-model","input":[{"type":"reasoning","id":"rs_9","summary":[],"encrypted_content":"self-contained"}],"store":false}`)
	f.row(t, 4)
	assert.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	// An id this gateway never issued is nobody's.
	w = f.post(t, 7, `{"model":"test-model","input":[{"type":"reasoning","id":"rs_never","summary":[]}],"store":false}`)
	assert.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assertRefusedRow(t, f.row(t, 5)[4], "admission")
}

func (f *responsesRawFixture) row(t *testing.T, n int) []model.UsageLog {
	t.Helper()
	return waitForUsageRows(t, f.db, n)
}

// A verdict on the request ends the stream where it was given, as it ends
// the non-stream request: the next route is not asked, and a translation
// does not serve it by dropping what the upstream objected to.
func TestResponses3A_StreamRefusalIsRelayedOnce(t *testing.T) {
	const refusal = `{"error":{"message":"Invalid value for 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`
	for _, tc := range []struct {
		name        string
		backupExtra string
	}{
		{"the next route is a translation", ""},
		{"the next route is another passthrough", passthrough},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			refusing := &responsesScriptedProvider{name: "raw-strict", answers: []responsesAnswer{{status: 400, body: refusal}}}
			backup := &responsesScriptedProvider{name: "raw-backup"}
			backup.answers = []responsesAnswer{{status: 200, body: `{"id":"resp_2","status":"completed","output":[]}`}}
			f := newResponsesRefusalFixture(t,
				responsesRouteSpec{name: refusing.name, prov: refusing, weight: 1, extra: passthrough},
				responsesRouteSpec{name: backup.name, prov: backup, extra: tc.backupExtra},
			)
			non := f.postBody(t, `{"model":"test-model","input":"hello","tools":[{"type":"function","name":"f"}]}`)
			require.Equal(t, http.StatusBadRequest, non.Code, "non-stream: body=%s", non.Body.String())
			f.row(t, 1)
			stream := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
			f.row(t, 2)
			assert.Equal(t, http.StatusBadRequest, stream.Code, "stream: body=%s", stream.Body.String())
			assert.Equal(t, non.Body.String(), stream.Body.String(), "the same answer in both modes")
			assert.Equal(t, int64(2), refusing.calls.Load())
			assert.Equal(t, int64(0), backup.calls.Load(), "the next route is never asked")
		})
	}
}

// A client's rejection is nobody's success. The non-stream path used to hand
// the upstream's 4xx to the engine as a good answer: a half-open circuit was
// closed by it, and the usage row said nothing about the attempt.
func TestResponses3A_ClientRejectionIsNotASuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			f := newResponsesRawFixture(t, passthrough, responsesAnswer{status: 400, body: `{"error":{"message":"Invalid value for 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`})
			// The route's circuit is half-open: it was open, its cooldown passed, and it is waiting for one probe.
			f.health.RecordBurstCooldown(f.provider.name, "raw-model", "model", 30*time.Millisecond)
			time.Sleep(60 * time.Millisecond)
			before := f.health.CircuitState(f.provider.name, "raw-model")
			require.Equal(t, provider.CircuitHalfOpen, before)

			body := `{"model":"test-model","input":"hi"}`
			if stream {
				body = `{"model":"test-model","input":"hi","stream":true}`
			}
			w := f.post(t, 7, body)
			rows := waitForUsageRows(t, f.db, 1)
			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, provider.CircuitHalfOpen, f.health.CircuitState(f.provider.name, "raw-model"), "a rejected request is no evidence that the route recovered")
			assert.Contains(t, string(rows[0].Attempts), f.provider.name, "the attempt is on the timeline; attempts=%s", string(rows[0].Attempts))
			assert.Contains(t, string(rows[0].Attempts), `"success":false`)
			assert.Equal(t, 400, rows[0].StatusCode)
			require.NotNil(t, rows[0].UpstreamStatus)
			assert.Equal(t, 400, *rows[0].UpstreamStatus)
		})
	}
}

// When the passthrough routes of a stream all fail, the usage row names the
// route that failed last and carries every refusal.
func TestResponses3A_StreamFailureIsFiledAgainstTheLastRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first := &responsesScriptedProvider{name: "raw-first", answers: []responsesAnswer{{status: 429, body: `{"error":{"message":"slow down"}}`, header: http.Header{"Retry-After": {"7"}}}}}
	last := &responsesScriptedProvider{name: "raw-last", answers: []responsesAnswer{{status: 500, body: `{"error":{"message":"boom","type":"server_error"}}`}}}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: first.name, prov: first, weight: 1, extra: passthrough},
		responsesRouteSpec{name: last.name, prov: last, extra: passthrough},
	)

	w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
	rows := f.row(t, 1)
	require.Equal(t, http.StatusBadGateway, w.Code, "body=%s", w.Body.String())
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ProviderID)
	assert.Equal(t, int64(2), *rows[0].ProviderID, "the route that answered last (provider 2), not routes[0]")
	attempts := string(rows[0].Attempts)
	assert.Contains(t, attempts, first.name)
	assert.Contains(t, attempts, last.name)
	assert.Contains(t, attempts, `"upstream_status":429`)
	assert.Contains(t, attempts, `"upstream_status":500`)
}
