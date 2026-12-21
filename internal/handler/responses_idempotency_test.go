package handler

import (
	"context"
	"errors"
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
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const responsesIdemBody = `{"model":"test-model","input":"hi"}`

// responsesCountingProvider is a chat upstream that always answers "ok" and
// counts its calls.
type responsesCountingProvider struct {
	name  string
	calls atomic.Int64
}

func (p *responsesCountingProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	p.calls.Add(1)
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (p *responsesCountingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, errors.New("not used on this path")
}

func (p *responsesCountingProvider) Name() string { return p.name }

var _ provider.Provider = (*responsesCountingProvider)(nil)

// responsesIdempotent serves /v1/responses on the translated (3B) path behind
// a real idempotency cache, called as an API-key holder calls it.
type responsesIdempotent struct {
	h     *ResponsesHandler
	cache *service.IdempotencyCache
	up    *responsesCountingProvider
	// after, when set, sits behind the handler on the test router — where
	// the gateway's reporting middleware sits.
	after gin.HandlerFunc
}

func newResponsesIdempotent(t *testing.T) *responsesIdempotent {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, _ := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	f := &responsesIdempotent{cache: service.NewIdempotencyCache(rdb), up: &responsesCountingProvider{name: "resp-ok"}}
	var prov provider.Provider = f.up
	f.h = NewResponsesHandler(newImageTestResolverFor(t, ``, prov), svc, nil, nil, nil, f.cache, nil)
	return f
}

func (f *responsesIdempotent) post(t *testing.T, idemKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	if f.after != nil {
		r.Use(f.after)
	}
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("X-Idempotency-Key", idemKey)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// A replay is answered from the store, never re-executed — so it is not
// charged to the key's call limit, whether the current guardrail policy lets
// it through or refuses it. A refused one used to count as a call.
func TestResponsesIdempotency_ReplayRefusedByGuardrailIsNotCharged(t *testing.T) {
	f := newResponsesIdempotent(t)
	f.h.SetGuardrailSvc(codexResponsesService(t, false)) // response-direction block on "SECRET"
	stored := []byte(`{"id":"resp_x","object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"SECRET"}]}]}`)
	require.NoError(t, f.cache.Set(t.Context(), 7, "k1", &service.CachedResponse{StatusCode: http.StatusOK, Body: stored}))

	var skipped any
	var skippedSet bool
	f.after = func(c *gin.Context) {
		c.Next()
		skipped, skippedSet = c.Get("skip_call_count")
	}
	w := f.post(t, "k1", responsesIdemBody)

	require.Equal(t, http.StatusBadRequest, w.Code, "the stored answer is refused under the current policy; body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "guardrail_blocked")
	assert.NotContains(t, w.Body.String(), "SECRET")
	assert.Equal(t, int64(0), f.up.calls.Load(), "a replay is never re-executed")
	require.True(t, skippedSet, "the handler must say that this request made no call")
	skippedBool, _ := skipped.(bool)
	assert.True(t, skippedBool, "a refused replay is as uncalled as an allowed one")
}

// One API key's idempotency keys are shared across endpoints. An entry is
// replayed only for this endpoint and the exact body it answered; anything
// else under that key is a conflict that is replied to, never re-executed.
func TestResponsesIdempotency_ReplayIsBoundToEndpointAndBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("same request replays without another upstream call", func(t *testing.T) {
		f := newResponsesIdempotent(t)
		first := f.post(t, "k1", responsesIdemBody)
		second := f.post(t, "k1", responsesIdemBody)
		require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())
		require.Equal(t, http.StatusOK, second.Code, "body=%s", second.Body.String())
		assert.Equal(t, first.Body.String(), second.Body.String())
		assert.Equal(t, int64(1), f.up.calls.Load(), "the replay must not reach the upstream")
	})

	t.Run("same key with another body is a conflict", func(t *testing.T) {
		f := newResponsesIdempotent(t)
		require.Equal(t, http.StatusOK, f.post(t, "k1", responsesIdemBody).Code)
		w := f.post(t, "k1", `{"model":"test-model","input":"something else"}`)
		assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "idempotency_conflict")
		assert.Equal(t, int64(1), f.up.calls.Load(), "a conflict is replied to, never re-executed")
	})

	t.Run("a stream turn does not replay the non-stream answer", func(t *testing.T) {
		f := newResponsesIdempotent(t)
		require.Equal(t, http.StatusOK, f.post(t, "k1", responsesIdemBody).Code)
		w := f.post(t, "k1", `{"model":"test-model","input":"hi","stream":true}`)
		assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, int64(1), f.up.calls.Load())
	})

	t.Run("a key created on another endpoint is a conflict", func(t *testing.T) {
		f := newResponsesIdempotent(t)
		require.NoError(t, f.cache.SetWithBinding(t.Context(), 7, "k1", &service.CachedResponse{
			StatusCode: http.StatusOK, Body: []byte(`{"id":"chatcmpl-x","object":"chat.completion"}`),
		}, service.IdemBinding{Endpoint: "/v1/chat/completions", Fingerprint: idemBodyFingerprint([]byte(responsesIdemBody))}))
		w := f.post(t, "k1", responsesIdemBody)
		assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, int64(0), f.up.calls.Load(), "the chat answer is not replayed as a Responses answer")
	})

	t.Run("an entry written before the binding existed still replays", func(t *testing.T) {
		f := newResponsesIdempotent(t)
		cached := []byte(`{"id":"resp_old","object":"response","output":[]}`)
		require.NoError(t, f.cache.Set(t.Context(), 7, "k1", &service.CachedResponse{StatusCode: http.StatusOK, Body: cached}))
		w := f.post(t, "k1", responsesIdemBody)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, string(cached), w.Body.String())
		assert.Equal(t, int64(0), f.up.calls.Load())
	})
}
