package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// An upstream's verdict on the request itself, as the gateway runs in
// production — with the error classifier. Before, every 400 was the route's
// persistent failure: one malformed request opened the model's circuit and
// the next request was answered 503.

// upstreamVerdict is the 400 a client mistake gets from an OpenAI-protocol
// upstream.
var upstreamVerdict = provider.ErrorFromResponse(http.StatusBadRequest,
	[]byte(`{"error":{"message":"Invalid value for 'max_tokens': must be at least 16.","type":"invalid_request_error","param":"max_tokens"}}`), nil)

// upstreamLacksModel is the route's own failure: the model does not exist
// there, in either of the two spellings seen in the wild.
func upstreamLacksModel(asZhipu bool) *provider.ProviderError {
	if asZhipu {
		return provider.ErrorFromResponse(http.StatusBadRequest,
			[]byte(`{"error":{"code":"2013","message":"invalid params, unknown model 'x' (2013)"}}`), nil)
	}
	return provider.ErrorFromResponse(http.StatusNotFound,
		[]byte(`{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","code":"model_not_found"}}`), nil)
}

// verdictProvider answers "ok", or refuses with the error it currently holds.
type verdictProvider struct {
	name  string
	calls atomic.Int64
	err   atomic.Pointer[provider.ProviderError]
}

func (p *verdictProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	p.calls.Add(1)
	if err := p.err.Load(); err != nil {
		return nil, err
	}
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (p *verdictProvider) StreamChat(ctx context.Context, req *domain.OpenAIRequest, key string) (<-chan domain.SSEChunk, error) {
	if _, err := p.Chat(ctx, req, key); err != nil {
		return nil, err
	}
	ch := make(chan domain.SSEChunk, 2)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Content: "ok"}}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func (p *verdictProvider) Name() string { return p.name }

func (p *verdictProvider) refuseWith(err *provider.ProviderError) {
	p.err.Store(err)
}

// judgingClassifier is the classifier the gateway injects, over the rule
// table of db (empty here: the built-in verdicts only).
func judgingClassifier(t *testing.T, db *gorm.DB) *service.ErrorClassifier {
	t.Helper()
	if err := db.AutoMigrate(&model.ErrorClassificationRule{}); err != nil {
		t.Fatalf("migrate error rules: %v", err)
	}
	return service.NewErrorClassifier(service.AdaptErrorRuleLoader(repository.NewErrorRuleRepo(db)), time.Minute)
}

// Two routes behind the model: the first refuses while asked to, the second
// always serves. The tracker opens a circuit on a single counted failure, so
// a rejection that is recorded anywhere shows at once.
func verdictChain(a, b *verdictProvider) ([]*router.RouteResult, *provider.HealthTracker) {
	health := provider.NewHealthTrackerWithConfig(1, time.Minute)
	routes := []*router.RouteResult{
		{Provider: a, ProviderModel: "m", ProviderRow: &model.Provider{AdapterType: "openai_compatible"}},
		{Provider: b, ProviderModel: "m", ProviderRow: &model.Provider{AdapterType: "openai_compatible"}},
	}
	return routes, health
}

// /v1/chat/completions: the rejection reaches the client as the upstream
// wrote it, the next node is not asked, and the route stays healthy.
func TestChat_UpstreamVerdictOnTheRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// One usage service for both subtests: its table is shared in memory and
	// must not be recreated under a writer the previous subtest left behind.
	svc, db := newUsageSvc(t)
	classifier := judgingClassifier(t, db)
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "json"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			before := len(waitForUsageRows(t, db, 0))
			a := &verdictProvider{name: "verdict-a"}
			a.refuseWith(upstreamVerdict)
			b := &verdictProvider{name: "verdict-b"}
			routes, health := verdictChain(a, b)
			h := &OpenAIHandler{usageSvc: svc, health: health, classifier: classifier}
			req := &domain.OpenAIRequest{Model: "test-model", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
			call := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				if stream {
					h.handleStream(c, routes, req, nil, 0, time.Now(), "")
				} else {
					h.handleNonStream(c, routes, req, nil, 0, time.Now(), "")
				}
				return w
			}

			w := call()
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			assert.Contains(t, w.Body.String(), "Invalid value for 'max_tokens'", "the upstream's own wording")
			assert.Equal(t, int64(0), b.calls.Load(), "the next node is not asked")
			assert.Equal(t, provider.CircuitClosed, health.CircuitState(a.name, "m"), "nothing is held against the route")

			// The client fixes its request: the same node serves it.
			a.err.Store(nil)
			w = call()
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, int64(2), a.calls.Load(), "the same node serves the next request")
			assert.Equal(t, int64(0), b.calls.Load())
			// Both requests are filed before the subtest ends: a writer the
			// next one's cleanup cuts off reads as a lost ledger row.
			waitForUsageRows(t, db, before+2)
		})
	}
}

// /v1/chat/completions: the same 400 that blames the model is the route's
// failure, and the chain still moves on (2026-11-10, the unknown model).
func TestChat_UnknownModelStillFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	classifier := judgingClassifier(t, db)
	for _, asZhipu := range []bool{false, true} {
		asZhipu := asZhipu
		name := "404 model_not_found"
		if asZhipu {
			name = "400 as Zhipu spells it"
		}
		t.Run(name, func(t *testing.T) {
			before := len(waitForUsageRows(t, db, 0))
			a := &verdictProvider{name: "verdict-a"}
			a.refuseWith(upstreamLacksModel(asZhipu))
			b := &verdictProvider{name: "verdict-b"}
			routes, health := verdictChain(a, b)
			h := &OpenAIHandler{usageSvc: svc, health: health, classifier: classifier}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			h.handleNonStream(c, routes, &domain.OpenAIRequest{Model: "test-model", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Equal(t, int64(1), a.calls.Load())
			assert.Equal(t, int64(1), b.calls.Load(), "the node that has the model serves")
			assert.Equal(t, provider.CircuitOpen, health.CircuitState(a.name, "m"))
			waitForUsageRows(t, db, before+1)
		})
	}
}
