package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The client is answered in the name it asked for. The chat wire handed on the
// upstream's own name for what served the request — a deployment name, a
// snapshot, another vendor's — and a client that tells models apart by it (a
// tokenizer, a price table, a feature flag) did not recognize the answer.
func TestChat_AnswersInTheRequestedModel(t *testing.T) {
	t.Parallel()

	const upstreamName = `,"model":"upstream-deployment-2024-08-06"`
	answer := `{"id":"c1","object":"chat.completion"` + upstreamName + `,"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	up := newChatUpstream(t, &chatUpstream{nonStream: answer})
	h, db := chatHandlerFor(t, up)

	w := postGateway(t, h, `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"model":"test-model"`)
	assert.NotContains(t, w.Body.String(), "upstream-deployment", "the upstream's own name is not the client's to read")

	// The ledger still names what served the request.
	rows := waitForUsageRows(t, db, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, "test-model", rows[0].ModelRequested)

	up = newChatUpstream(t, &chatUpstream{stream: []string{
		`{"id":"c1","object":"chat.completion.chunk"` + upstreamName + `,"choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk"` + upstreamName + `,"choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk"` + upstreamName + `,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
	}})
	h, _ = chatHandlerFor(t, up)
	w = postGateway(t, h, `{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	assert.Equal(t, 3, strings.Count(body, `"model":"test-model"`), "every frame carries the requested name")
	assert.NotContains(t, body, "upstream-deployment")
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
}

// The answer to a request carrying X-Idempotency-Key is kept for a replay
// before it is written, not after. Between the two the process could go down
// with the answer delivered and nothing remembered of it, and the client's
// retry of the same key ran the request — and paid for it — a second time. A
// client that left before the answer could be written is the same case: the
// answer is kept.
func TestChat_IdempotentAnswerIsKeptBeforeItIsWritten(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{nonStream: `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`})
	usageSvc, _ := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	idem := service.NewIdempotencyCache(rdb)
	reg := provider.NewRegistry()
	reg.Register("fake", provider.NewOpenAICompatible("fake", up.URL, 5*time.Second))
	resolver := router.NewResolver(reg, &retestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, idem, nil, nil)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 42}) })
	// A client that stopped reading: every body write fails.
	r.Use(func(c *gin.Context) { c.Writer = &responsesGoneWriter{ResponseWriter: c.Writer} })
	r.POST("/v1/chat/completions", h.HandleChatCompletions)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Idempotency-Key", "k-before-write")
	r.ServeHTTP(httptest.NewRecorder(), req)

	cached, found := idem.Get(t.Context(), 42, "k-before-write")
	require.True(t, found, "the answer is kept although it could not be written")
	assert.Equal(t, http.StatusOK, cached.StatusCode)
	assert.Contains(t, string(cached.Body), `"content":"hello"`)
}
