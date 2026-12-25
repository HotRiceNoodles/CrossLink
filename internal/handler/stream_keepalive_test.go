package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The status and headers of a stream go out with its first frame. A chain
// that takes long to get there — an upstream thinking, a route being failed
// over — kept the client's connection silent all the while, and a proxy or
// load balancer in front of the gateway drops a connection that stays idle
// that long. While the wait lasts a comment line goes out on every
// server.stream_keepalive_interval; a chain that then fails can only say so
// in-band.

// slowFirstFrameProvider connects at once and shows its first frame only after
// delay. With no frames it stays silent until the caller goes away.
type slowFirstFrameProvider struct {
	name   string
	frames []domain.SSEChunk
	delay  time.Duration
}

func (p *slowFirstFrameProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}

func (p *slowFirstFrameProvider) StreamChat(ctx context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, len(p.frames)+1)
	go func() {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			close(ch)
			return
		}
		for _, f := range p.frames {
			ch <- f
		}
		close(ch)
	}()
	return ch, nil
}

func (p *slowFirstFrameProvider) Name() string { return p.name }

func chatKeepAliveStream(t *testing.T, p provider.Provider, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	usageSvc, _ := newUsageSvc(t)
	h := &OpenAIHandler{usageSvc: usageSvc}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	h.handleStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "keepalive")
	return w
}

func TestChatStream_KeepsTheClientConnectionWarmWhileWaitingForTheFirstFrame(t *testing.T) {
	service.SetStreamKeepAliveInterval(10 * time.Millisecond)
	defer service.SetStreamKeepAliveInterval(0)

	p := &slowFirstFrameProvider{name: "slow", delay: 60 * time.Millisecond, frames: []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{Content: "here it is"}, ""),
		deltaChunk(domain.OpenAIChunkDelta{}, "stop"),
		{Done: true},
	}}
	w := chatKeepAliveStream(t, p, context.Background())

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
	body := w.Body.String()
	require.True(t, strings.HasPrefix(body, keepAliveLine), "the first bytes on the wire are keep-alives; body=%q", body)
	assert.GreaterOrEqual(t, strings.Count(body, keepAliveLine), 2, "60ms of waiting at a 10ms interval")
	assert.Contains(t, body, "here it is")
	assert.NotContains(t, body, "stream_interrupted")
}

// Once keep-alives went out the response is a 200 stream: a chain that then
// fails says so in the stream, where before the first frame it would have said
// so with a status code.
func TestChatStream_AChainThatFailsAfterTheKeepAliveAnswersInBand(t *testing.T) {
	service.SetStreamKeepAliveInterval(10 * time.Millisecond)
	service.SetStreamFirstFrameTimeout(60 * time.Millisecond)
	defer service.SetStreamKeepAliveInterval(0)
	defer service.SetStreamFirstFrameTimeout(0)

	p := &slowFirstFrameProvider{name: "silent", delay: time.Hour} // silent until the first-frame deadline stops it
	w := chatKeepAliveStream(t, p, context.Background())

	require.Equal(t, http.StatusOK, w.Code, "committed by the keep-alive")
	body := w.Body.String()
	require.True(t, strings.HasPrefix(body, keepAliveLine), "body=%q", body)
	assert.Contains(t, body, `data: {"error":`, "the failure is told in the stream; body=%q", body)
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"), "closed the way every ended chat stream is; body=%q", body)
}

func TestMessagesStream_KeepsTheClientConnectionWarmWhileWaitingForTheFirstFrame(t *testing.T) {
	service.SetStreamKeepAliveInterval(10 * time.Millisecond)
	defer service.SetStreamKeepAliveInterval(0)

	_, db := newUsageSvc(t)
	p := &slowFirstFrameProvider{name: "fake", delay: 60 * time.Millisecond, frames: []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{Content: "here it is"}, ""),
		deltaChunk(domain.OpenAIChunkDelta{}, "stop"),
		{Done: true},
	}}
	h, _ := retestMessagesHandler(t, db, nil, nil, p)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	h.HandleMessages(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	require.True(t, strings.HasPrefix(body, keepAliveLine), "body=%q", body)
	assert.Contains(t, body, "event: message_start")
	assert.Contains(t, body, "here it is")
	assert.NotContains(t, body, "stream_interrupted")
}

func responsesKeepAlivePost(t *testing.T, f *responsesRefusalFixture, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi","stream":true}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestResponsesStream_KeepsTheClientConnectionWarmAndTellsAFailureInBand(t *testing.T) {
	service.SetStreamKeepAliveInterval(10 * time.Millisecond)
	defer service.SetStreamKeepAliveInterval(0)

	slow := &slowFirstFrameProvider{name: "slow", delay: 60 * time.Millisecond, frames: []domain.SSEChunk{
		deltaChunk(domain.OpenAIChunkDelta{Content: "here it is"}, ""),
		deltaChunk(domain.OpenAIChunkDelta{}, "stop"),
		{Done: true},
	}}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: slow.name, prov: slow, weight: 1})
	w := responsesKeepAlivePost(t, f, context.Background())
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	require.True(t, strings.HasPrefix(body, keepAliveLine), "body=%q", body)
	assert.Contains(t, body, "event: response.created")
	assert.Contains(t, body, "here it is")

	silent := &slowFirstFrameProvider{name: "silent", delay: time.Hour}
	g := newResponsesRefusalFixture(t, responsesRouteSpec{name: silent.name, prov: silent, weight: 1})
	service.SetStreamFirstFrameTimeout(60 * time.Millisecond)
	defer service.SetStreamFirstFrameTimeout(0)
	w = responsesKeepAlivePost(t, g, context.Background())
	require.Equal(t, http.StatusOK, w.Code, "committed by the keep-alive; body=%s", w.Body.String())
	body = w.Body.String()
	require.True(t, strings.HasPrefix(body, keepAliveLine), "body=%q", body)
	assert.Contains(t, body, "event: error", "the failure is told in the stream; body=%q", body)
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"), "body=%q", body)
}
