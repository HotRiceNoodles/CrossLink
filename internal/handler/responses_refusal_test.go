package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// responsesAnswer is one scripted answer of a passthrough upstream.
type responsesAnswer struct {
	status int
	body   string
	header http.Header
}

// responsesScriptedProvider is a passthrough upstream that answers each call
// with the next scripted answer (the last one repeats). It offers the
// response header, like the real OpenAI-compatible adapter. A respond func,
// when set, replaces the scripted answers — for bodies that stall or break.
// It keeps a copy of every request body it was handed (received).
type responsesScriptedProvider struct {
	name    string
	answers []responsesAnswer
	respond func(ctx context.Context) (io.ReadCloser, int, http.Header, error)
	calls   atomic.Int64

	mu     sync.Mutex
	bodies [][]byte
}

func (p *responsesScriptedProvider) ResponsesWithHeader(ctx context.Context, body []byte, key string) (io.ReadCloser, int, http.Header, error) {
	p.mu.Lock()
	p.bodies = append(p.bodies, bytes.Clone(body))
	p.mu.Unlock()
	n := int(p.calls.Add(1)) - 1
	if p.respond != nil {
		return p.respond(ctx)
	}
	if n >= len(p.answers) {
		n = len(p.answers) - 1
	}
	a := p.answers[n]
	return io.NopCloser(strings.NewReader(a.body)), a.status, a.header, nil
}

func (p *responsesScriptedProvider) Responses(ctx context.Context, body []byte, key string) (io.ReadCloser, int, error) {
	rc, status, _, err := p.ResponsesWithHeader(ctx, body, key)
	return rc, status, err
}

func (p *responsesScriptedProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	p.calls.Add(1)
	return nil, errors.New("this upstream only speaks Responses")
}

func (p *responsesScriptedProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, errors.New("this upstream only speaks Responses")
}

func (p *responsesScriptedProvider) Name() string { return p.name }

// received lists the request bodies the upstream was handed, in order.
func (p *responsesScriptedProvider) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.bodies))
	for i, b := range p.bodies {
		out[i] = string(b)
	}
	return out
}

var (
	_ provider.Provider                = (*responsesScriptedProvider)(nil)
	_ provider.ResponsesProvider       = (*responsesScriptedProvider)(nil)
	_ provider.ResponsesHeaderProvider = (*responsesScriptedProvider)(nil)
)

// responsesRouteSpec is one mapping behind "test-model". Weight decides the
// order of the chain: a zero-weight route is never picked first, so it is
// the failover. model is the mapping's upstream model; empty names it after
// the provider, "<name>-model".
type responsesRouteSpec struct {
	name   string
	prov   provider.Provider
	weight int
	extra  string // mapping extra_config
	model  string // the mapping's upstream model; empty names it "<name>-model"
}

func newResponsesRefusalResolver(t *testing.T, specs ...responsesRouteSpec) *routerpkg.Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	rows := make([]model.ProviderModel, 0, len(specs))
	for i, s := range specs {
		reg.Register(s.name, s.prov)
		upstreamModel := s.model
		if upstreamModel == "" {
			upstreamModel = s.name + "-model"
		}
		rows = append(rows, model.ProviderModel{
			ID: int64(i + 1), ProviderModel: upstreamModel, Weight: s.weight, Status: 1,
			ExtraConfig: datatypes.JSON(s.extra), Provider: model.Provider{ID: int64(i + 1), Name: s.name, Status: 1},
		})
	}
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{"test-model": rows}}
	return routerpkg.NewResolver(reg, repo, provider.NewHealthTracker(),
		map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
		nil, nil, nil, nil)
}

// responsesRefusalFixture serves /v1/responses over the given chain, as an
// API-key holder calls it, with the usage rows landing in db.
type responsesRefusalFixture struct {
	h    *ResponsesHandler
	db   *gorm.DB
	post func(t *testing.T, idemKey string) *httptest.ResponseRecorder
}

func newResponsesRefusalFixture(t *testing.T, specs ...responsesRouteSpec) *responsesRefusalFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	f := &responsesRefusalFixture{db: db}
	f.h = NewResponsesHandler(newResponsesRefusalResolver(t, specs...), svc, nil, nil, nil, service.NewIdempotencyCache(rdb), nil)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", f.h.HandleResponses)
	f.post = func(t *testing.T, idemKey string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(responsesIdemBody))
		req.Header.Set("Content-Type", "application/json")
		if idemKey != "" {
			req.Header.Set("X-Idempotency-Key", idemKey)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	return f
}

func (f *responsesRefusalFixture) row(t *testing.T, n int) []model.UsageLog {
	t.Helper()
	return waitForUsageRows(t, f.db, n)
}

const responsesVendorError = `{"error":{"message":"deployment internal-xyz: quota state exhausted","type":"server_error","code":"quota_exhausted"}}`

func TestResponsesRelaysRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"400 in the upstream's JSON", 400, `{"error":{"message":"bad","code":"unsupported_parameter"}}`, true},
		{"413", 413, `{"error":{"message":"too large"}}`, true},
		{"415", 415, `{"error":{"message":"unsupported media type"}}`, true},
		{"422", 422, `{"error":{"message":"invalid"}}`, true},
		{"400 naming a missing model is a route failure", 400, `{"error":{"message":"no such model","code":"model_not_found"}}`, false},
		{"401 is a dead credential", 401, `{"error":{"message":"bad key"}}`, false},
		{"403", 403, `{"error":{"message":"forbidden"}}`, false},
		{"402", 402, `{"error":{"message":"payment required"}}`, false},
		{"404", 404, `{"error":{"message":"no such model"}}`, false},
		{"404 for a response the request named", 404, `{"error":{"message":"Item not found","type":"invalid_request_error","code":"previous_response_not_found"}}`, true},
		{"429", 429, `{"error":{"message":"slow down"}}`, false},
		{"500", 500, `{"error":{"message":"boom"}}`, false},
		{"503", 503, `{"error":{"message":"down"}}`, false},
		{"a proxy's HTML block page is not a client rejection", 403, "<html><body>403 Forbidden</body></html>", false},
		{"an empty 400 body", 400, "", false},
		{"a 2xx is not a refusal", 200, `{"id":"resp_1"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, responsesRelaysRefusal(tt.status, []byte(tt.body)))
		})
	}
}

// A 5xx from a passthrough upstream is a failure of that route: the chain
// moves on, and the ledger says what happened. It used to be relayed as the
// route's success — booked as a 200 with the health of the route cleared.
func TestResponses3A_ServerFailureFailsOver(t *testing.T) {
	up := &responsesScriptedProvider{name: "raw-down", answers: []responsesAnswer{{status: 503, body: responsesVendorError}}}
	backup := &responses3BCapturingProvider{}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`},
		responsesRouteSpec{name: backup.Name(), prov: backup},
	)

	w := f.post(t, "")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"output_text"`, "served by the translation")
	assert.Equal(t, int64(1), up.calls.Load())
	assert.NotNil(t, backup.got, "the failover was called")

	rows := f.row(t, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, 200, rows[0].StatusCode)
	attempts := string(rows[0].Attempts)
	assert.Contains(t, attempts, up.name, "the failed passthrough is on the timeline; attempts=%s", attempts)
	assert.Contains(t, attempts, `"success":false`)
	assert.Contains(t, attempts, `"upstream_status":503`)
}

func TestResponses3A_ServerFailureAloneIsA502(t *testing.T) {
	up := &responsesScriptedProvider{name: "raw-down", answers: []responsesAnswer{{status: 503, body: responsesVendorError}}}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.post(t, "")
	assert.Equal(t, http.StatusBadGateway, w.Code)
	rows := f.row(t, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, 502, rows[0].StatusCode, "filed as the gateway failure it is, not as a 200")
	require.NotNil(t, rows[0].UpstreamStatus)
	assert.Equal(t, 503, *rows[0].UpstreamStatus)
	assert.Equal(t, 0, rows[0].InputTokens)
}

// An upstream that rejects the request itself is the client's to see, in the
// upstream's own words and status — once. The row records the rejection as
// it happened, and nothing goes into the idempotency cache: a retry reaches
// the upstream again instead of replaying the stored error.
func TestResponses3A_ClientRejectionIsRelayedAndNeverCached(t *testing.T) {
	body := `{"error":{"message":"Unsupported parameter: foo.","type":"invalid_request_error","code":"unsupported_parameter","param":"foo"}}`
	up := &responsesScriptedProvider{name: "raw-strict", answers: []responsesAnswer{{status: 400, body: body}}}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	first := f.post(t, "k1")
	second := f.post(t, "k1")
	for _, w := range []*httptest.ResponseRecorder{first, second} {
		require.Equal(t, http.StatusBadRequest, w.Code)
		assert.Equal(t, body, w.Body.String(), "the upstream's own answer, as it wrote it")
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	}
	assert.Equal(t, int64(2), up.calls.Load(), "the retry is not answered from the idempotency cache")

	rows := f.row(t, 2)
	for _, row := range rows {
		assert.Equal(t, 400, row.StatusCode, "the real status, not 200")
		assert.Equal(t, "invalid_request_error", row.ErrorType, "the client's doing, not a provider failure")
		require.NotNil(t, row.UpstreamStatus)
		assert.Equal(t, 400, *row.UpstreamStatus)
		require.NotNil(t, row.UpstreamErrorCode)
		assert.Equal(t, "unsupported_parameter", *row.UpstreamErrorCode)
		require.NotNil(t, row.UpstreamErrorParam)
		assert.Equal(t, "foo", *row.UpstreamErrorParam)
		assert.Empty(t, row.ModelUsed, "nothing served the request")
		assert.Equal(t, 0, row.InputTokens)
		assert.Equal(t, 0, row.OutputTokens)
	}
}

// A dead credential, a forbidden key, an exhausted quota, a missing model and
// a rate limit are never handed to the client as that client's own problem
// (it would read a 401 as "my key is bad"): they are route failures, answered
// the way every other route answers them.
func TestResponses3A_CredentialAndQuotaRefusalsAreNotRelayed(t *testing.T) {
	for _, tc := range []struct {
		status   int
		want     int
		wantCode string
	}{
		{http.StatusUnauthorized, http.StatusBadGateway, "server_error"},
		{http.StatusForbidden, http.StatusBadGateway, "server_error"},
		{http.StatusPaymentRequired, http.StatusBadGateway, "server_error"},
		{http.StatusNotFound, http.StatusBadGateway, "server_error"},
		{http.StatusTooManyRequests, http.StatusTooManyRequests, "rate_limit_exceeded"},
	} {
		tc := tc
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			body := `{"error":{"message":"vendor internal detail","type":"vendor_error","code":"x"}}`
			up := &responsesScriptedProvider{name: "raw-refuses", answers: []responsesAnswer{{status: tc.status, body: body, header: http.Header{"Retry-After": {"7"}}}}}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

			w := f.post(t, "")
			assert.Equal(t, tc.want, w.Code)
			assert.NotEqual(t, body, w.Body.String(), "not the upstream's body verbatim")
			assert.Equal(t, tc.wantCode, responsesErrorOf(t, w)["code"], "the error code chat answers for the same upstream status")
			if tc.status == http.StatusTooManyRequests {
				assert.Equal(t, "7", w.Header().Get("Retry-After"), "the upstream's back-off hint rides the response header")
			}

			rows := f.row(t, 1)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].UpstreamStatus)
			assert.Equal(t, tc.status, *rows[0].UpstreamStatus)
			require.NotNil(t, rows[0].ErrorStage)
			assert.Equal(t, "upstream", *rows[0].ErrorStage)
		})
	}
}

// A mapping that names a model the upstream does not have is that route's
// failure, not a relayed rejection: it goes through the fallback engine, so
// the attempt is on the timeline and the row names the upstream's code — the
// operator sees a stale mapping instead of a stream of 200s. This fixture
// carries no error classifier, so nothing moves the chain on; with the one the
// gateway injects it does — see TestResponses3A_UnknownModelFailsOverWithClassifier.
func TestResponses3A_MissingModelIsARouteFailure(t *testing.T) {
	up := &responsesScriptedProvider{name: "raw-lacks-model", answers: []responsesAnswer{{status: 400, body: `{"error":{"message":"The model does not exist","type":"invalid_request_error","code":"model_not_found"}}`}}}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.post(t, "")
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, "The model does not exist", responsesErrorOf(t, w)["message"])

	rows := f.row(t, 1)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].UpstreamErrorCode)
	assert.Equal(t, "model_not_found", *rows[0].UpstreamErrorCode)
	require.NotNil(t, rows[0].UpstreamStatus)
	assert.Equal(t, 400, *rows[0].UpstreamStatus)
	attempts := string(rows[0].Attempts)
	assert.Contains(t, attempts, `"success":false`, "a failed attempt on the timeline; attempts=%s", attempts)
}
