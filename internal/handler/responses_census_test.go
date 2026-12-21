package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The census of what /v1/responses carries that the gateway does not model
// (gateway adaptation plan §20). The request builders and the census
// collector come from the community test files of the same package.

// censusResponses3A is a passthrough upstream answering with a fixed status
// and body.
type censusResponses3A struct {
	status int
	body   []byte
}

func (p *censusResponses3A) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}
func (p *censusResponses3A) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}
func (p *censusResponses3A) Name() string { return "resp-census-3a" }
func (p *censusResponses3A) Responses(_ context.Context, _ []byte, _ string) (io.ReadCloser, int, error) {
	return io.NopCloser(bytes.NewReader(p.body)), p.status, nil
}

// censusResponses3B is a translation upstream whose Chat answers as configured.
type censusResponses3B struct{ err error }

func (p *censusResponses3B) Chat(_ context.Context, _ *domain.OpenAIRequest, _ string) (*domain.OpenAIResponse, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}
func (p *censusResponses3B) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}
func (p *censusResponses3B) Name() string { return "resp-census-3b" }

var (
	_ provider.ResponsesProvider = (*censusResponses3A)(nil)
	_ provider.Provider          = (*censusResponses3B)(nil)
)

// responsesCensus drives /v1/responses through the census middleware, as the
// gateway chain does (there is no admission middleware on this endpoint), and
// returns the status and the census rows.
func responsesCensus(t *testing.T, extraCfg string, prov provider.Provider, body string) (int, map[string]unknownparams.Item) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	census := &censusCollector{}
	svc, _ := newUsageSvc(t)
	r := gin.New()
	r.Use(middleware.UnknownParams(census))
	h := NewResponsesHandler(newImageTestResolverFor(t, extraCfg, prov), svc, nil, nil, nil, nil, nil)
	r.POST("/v1/responses", h.HandleResponses)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, census.rows()
}

// Two fields the Responses request struct does not model.
const censusResponsesBody = `{"model":"test-model","input":"hi","service_tier":"priority","future_flag":1}`

func TestResponsesCensus_PassthroughForwardsAndNamesTheRefusingUpstream(t *testing.T) {
	const completed = `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`

	status, rows := responsesCensus(t, `{"supports_responses":true}`, &censusResponses3A{status: http.StatusOK, body: []byte(completed)}, censusResponsesBody)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, rows, 2)
	for name, row := range rows {
		assert.Equal(t, unknownparams.KindParam, row.Kind, name)
		assert.Equal(t, int64(1), row.Seen, name)
		assert.Equal(t, int64(1), row.Forwarded, "%s: the original body reaches a passthrough upstream as it is", name)
		assert.Zero(t, row.Stripped, name)
		assert.Zero(t, row.Rejected, name)
	}

	// The upstream refuses one of them: the refusal is passed through with its
	// status, and the census blames that upstream by name.
	status, rows = responsesCensus(t, `{"supports_responses":true}`,
		&censusResponses3A{status: http.StatusBadRequest, body: []byte(`{"error":{"message":"Unknown parameter: future_flag","type":"invalid_request_error"}}`)},
		censusResponsesBody)
	require.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, int64(1), rows["param:future_flag"].Rejected)
	assert.Equal(t, int64(1), rows["param:future_flag"].Forwarded, "a rejected name is also a forwarded one")
	require.Len(t, rows["param:future_flag"].RejectedBy, 1)
	assert.Equal(t, "resp-census-3a", rows["param:future_flag"].RejectedBy[0].Provider)
	assert.Equal(t, "img-1", rows["param:future_flag"].RejectedBy[0].Model, "the upstream's own model id")
	assert.Equal(t, int64(1), rows["param:future_flag"].RejectedBy[0].Count)
	assert.Zero(t, rows["param:service_tier"].Rejected, "the message names the other field only")
	assert.Nil(t, rows["param:service_tier"].RejectedBy)
}

// A translation rebuilds the body from the request struct: the fields are
// stripped, so nothing of them reached the upstream and an upstream refusal
// is never blamed on them.
func TestResponsesCensus_TranslationStrips(t *testing.T) {
	status, rows := responsesCensus(t, `{}`, &censusResponses3B{}, censusResponsesBody)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, rows, 2)
	for name, row := range rows {
		assert.Equal(t, int64(1), row.Stripped, "%s: dropped by the translation", name)
		assert.Zero(t, row.Forwarded, name)
		assert.Zero(t, row.Rejected, name)
	}

	refused := &provider.ProviderError{StatusCode: http.StatusBadRequest, ErrorType: provider.ErrorBadRequest,
		Message: "provider bad request: bad input", UpstreamMessage: "bad input"}
	status, rows = responsesCensus(t, `{}`, &censusResponses3B{err: refused}, censusResponsesBody)
	require.Equal(t, http.StatusBadRequest, status, "the upstream's rejection of the request is answered as the client's 400, as on chat")
	for name, row := range rows {
		assert.Equal(t, int64(1), row.Stripped, name)
		assert.Zero(t, row.Rejected, "%s: a field that never reached the upstream cannot be what it refused", name)
	}
}

// A passthrough stream refused at connect: the refusal's body is read before
// the stream lane moves on, so the census still blames the upstream — and
// with no route left to translate to, the upstream's own answer is relayed.
func TestResponsesCensus_StreamRefusalIsCounted(t *testing.T) {
	body := strings.Replace(censusResponsesBody, `"input":"hi",`, `"input":"hi","stream":true,`, 1)
	status, rows := responsesCensus(t, `{"supports_responses":true}`,
		&censusResponses3A{status: http.StatusBadRequest, body: []byte(`{"error":{"message":"Unknown parameter: future_flag"}}`)}, body)
	require.Equal(t, http.StatusBadRequest, status, "no translation route is left to fall back to: the upstream's rejection is relayed as on the non-stream path")
	assert.Equal(t, int64(1), rows["param:future_flag"].Forwarded)
	assert.Equal(t, int64(1), rows["param:future_flag"].Rejected)
	require.Len(t, rows["param:future_flag"].RejectedBy, 1)
	assert.Equal(t, "resp-census-3a", rows["param:future_flag"].RejectedBy[0].Provider)
}

// A request with nothing unmodeled reports nothing.
func TestResponsesCensus_NothingUnmodeledReportsNothing(t *testing.T) {
	const completed = `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`
	status, rows := responsesCensus(t, `{"supports_responses":true}`, &censusResponses3A{status: http.StatusOK, body: []byte(completed)},
		`{"model":"test-model","input":"hi","max_output_tokens":16}`)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, rows)
}

func TestResponsesCensus_Helpers(t *testing.T) {
	t.Parallel()

	carry := &domain.ProtocolExtensions{SourceProtocol: "responses", RawParams: map[string]json.RawMessage{
		"future_flag":  json.RawMessage(`1`),
		"service_tier": json.RawMessage(`"priority"`),
		"alpha":        json.RawMessage(`null`),
	}}
	strips := new([]upstream.ParamStrip)
	auditResponsesCarry(upstream.WithStripSink(context.Background(), strips), carry, "p")
	var audited []string
	for _, s := range *strips {
		audited = append(audited, s.Param)
		assert.Equal(t, provider.CrossProtocolStripReason, s.Reason)
		assert.Equal(t, "p", s.Provider)
	}
	assert.Equal(t, []string{"alpha", "future_flag", "service_tier"}, audited, "sorted, whatever the map order")

	strips = new([]upstream.ParamStrip)
	auditResponsesCarry(upstream.WithStripSink(context.Background(), strips), nil, "p")
	assert.Empty(t, *strips, "nothing carried, nothing recorded")

	assert.Equal(t, "nope", upstreamMessageOf([]byte(`{"error":{"message":"nope"}}`)))
	assert.Equal(t, "bare", upstreamMessageOf([]byte(`{"message":"bare"}`)))
	assert.Equal(t, "plain", upstreamMessageOf([]byte(`{"error":"plain"}`)))
	assert.Equal(t, "", upstreamMessageOf([]byte(`not json`)))
}
