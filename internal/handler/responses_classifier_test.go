package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// /v1/responses with the error classifier the gateway injects (every fallback
// engine the handler builds carries it): an upstream's deterministic failure
// no longer stops the chain, and a verdict on the request itself no longer
// opens a circuit.

// responsesVerdictChain maps "test-model" to two translation upstreams: the
// first, with all the weight, and the failover behind it.
func responsesVerdictChain(t *testing.T, classify bool) (*responsesRefusalFixture, *verdictProvider, *verdictProvider) {
	t.Helper()
	a := &verdictProvider{name: "verdict-a"}
	b := &verdictProvider{name: "verdict-b"}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: a.name, prov: a, weight: 1},
		responsesRouteSpec{name: b.name, prov: b},
	)
	if classify {
		f.h.SetClassifier(judgingClassifier(t, f.db))
	}
	return f, a, b
}

func (f *responsesRefusalFixture) postBody(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func responsesBodyOf(stream bool) string {
	if stream {
		return `{"model":"test-model","input":"hi","stream":true}`
	}
	return `{"model":"test-model","input":"hi"}`
}

// A mapping whose first upstream does not have the model is that route's
// persistent failure: the chain moves on, and the timeline says so — whether
// the upstream spells it 404 or, like Zhipu, as a 400 (coverage matrix G-R5).
// Without the classifier the engine keeps its legacy reading — stop at the
// refusal — and the request fails with a healthy upstream next in line.
func TestResponsesClassifier_UnknownModelFailsOver(t *testing.T) {
	for _, tc := range []struct {
		name     string
		asZhipu  bool
		classify bool
		stream   bool
	}{
		{"json/404/with classifier", false, true, false},
		{"json/400 as Zhipu spells it/with classifier", true, true, false},
		{"stream/404/with classifier", false, true, true},
		{"stream/400 as Zhipu spells it/with classifier", true, true, true},
		{"json/404/without classifier", false, false, false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f, a, b := responsesVerdictChain(t, tc.classify)
			a.refuseWith(upstreamLacksModel(tc.asZhipu))
			w := f.postBody(t, responsesBodyOf(tc.stream))
			rows := f.row(t, 1)

			assert.Equal(t, int64(1), a.calls.Load(), "the weighted upstream is tried first")
			if !tc.classify {
				assert.Equal(t, http.StatusBadGateway, w.Code, "legacy reading: the chain stops at the refusal; body=%s", w.Body.String())
				assert.Equal(t, int64(0), b.calls.Load(), "the healthy upstream is never reached")
				return
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, int64(1), b.calls.Load(), "the request is served by the failover")
			if tc.stream {
				assert.Contains(t, w.Body.String(), "response.completed", "the stream runs to its terminal event")
			} else {
				assert.Contains(t, w.Body.String(), `"output_text"`, "the reply is a Responses body")
			}
			require.Len(t, rows, 1)
			attempts := string(rows[0].Attempts)
			assert.Contains(t, attempts, `"persistent":true`, "the refusal is recorded as persistent; attempts=%s", attempts)
			assert.Contains(t, attempts, a.name)
			assert.Contains(t, attempts, b.name)
		})
	}
}

// The regression that kept the classifier off this endpoint: a client's own
// 400 was read as the model's persistent failure — one bad request and the
// model's circuit was open, the next request 503. It is the upstream's verdict
// on the request: answered as written, passed on to nobody, recorded nowhere.
func TestResponsesClassifier_ClientRejectionOpensNoCircuit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "json"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			f, a, b := responsesVerdictChain(t, true)
			a.refuseWith(upstreamVerdict)
			body := responsesBodyOf(stream)

			w := f.postBody(t, body)
			f.row(t, 1)
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, "Invalid value for 'max_tokens': must be at least 16.", responsesErrorOf(t, w)["message"], "the upstream's own wording")
			assert.Equal(t, int64(0), b.calls.Load(), "the next node is not asked")

			// The client fixes its request: the same upstream serves it.
			a.err.Store(nil)
			w = f.postBody(t, body)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, int64(2), a.calls.Load(), "the same upstream serves the next request: its circuit never opened")
			assert.Equal(t, int64(0), b.calls.Load())
			if stream {
				assert.Contains(t, w.Body.String(), "response.completed")
			} else {
				assert.Contains(t, w.Body.String(), `"output_text"`)
			}
		})
	}
}

// The raw passthrough, same classifier: an upstream that does not have the
// model is that route's failure, and the chain moves on to the translation
// behind it — on the stream path too.
func TestResponses3A_UnknownModelFailsOverWithClassifier(t *testing.T) {
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "json"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			up := &responsesScriptedProvider{name: "raw-lacks-model", answers: []responsesAnswer{{status: 400,
				body: `{"error":{"message":"The model does not exist","type":"invalid_request_error","code":"model_not_found"}}`}}}
			backup := &verdictProvider{name: "verdict-backup"}
			f := newResponsesRefusalFixture(t,
				responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough},
				responsesRouteSpec{name: backup.name, prov: backup},
			)
			f.h.SetClassifier(judgingClassifier(t, f.db))

			w := f.postBody(t, responsesBodyOf(stream))
			rows := f.row(t, 1)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			if stream {
				assert.Contains(t, w.Body.String(), "response.completed", "served by the translated stream")
			} else {
				assert.Contains(t, w.Body.String(), `"output_text"`, "served by the translation")
			}
			assert.Equal(t, int64(1), backup.calls.Load(), "the failover was called")
			require.Len(t, rows, 1)
			if stream {
				return // the passthrough loop of the stream path keeps no attempt timeline
			}
			attempts := string(rows[0].Attempts)
			assert.Contains(t, attempts, `"persistent":true`, "attempts=%s", attempts)
			assert.Contains(t, attempts, up.name)
			assert.Contains(t, attempts, backup.name)
		})
	}
}

// A continuation the upstream no longer has is the client's to see: relayed
// as written, and no verdict on the route.
func TestResponses3A_UnknownResponseIsRelayed(t *testing.T) {
	body := `{"error":{"message":"Item with id 'resp_gone' not found.","type":"invalid_request_error","param":null,"code":"previous_response_not_found"}}`
	up := &responsesScriptedProvider{name: "raw-forgetful", answers: []responsesAnswer{{status: 404, body: body}}}
	backup := &responses3BCapturingProvider{}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough},
		responsesRouteSpec{name: backup.Name(), prov: backup},
	)
	f.h.SetClassifier(judgingClassifier(t, f.db))

	w := f.postBody(t, `{"model":"test-model","input":"hi","previous_response_id":"resp_gone"}`)
	rows := f.row(t, 1)
	require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, body, w.Body.String(), "the upstream's own answer, as it wrote it")
	assert.Nil(t, backup.got, "a continuation cannot be served by another upstream anyway")
	require.Len(t, rows, 1)
	assert.Equal(t, 404, rows[0].StatusCode)
}
