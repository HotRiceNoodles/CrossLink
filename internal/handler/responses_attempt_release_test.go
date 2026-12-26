package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttemptRelease(t *testing.T) {
	t.Parallel()

	var order []string
	r := &attemptRelease{}
	r.add(nil) // nothing was acquired for this one
	r.add(func() { order = append(order, "guard") })
	r.add(func() { order = append(order, "cancel") })
	r.add(func() { order = append(order, "body") })
	r.run()
	r.run() // the deferred call after an explicit one releases nothing twice
	r.add(func() { order = append(order, "late") })
	r.run() // nor anything registered after it ran
	assert.Equal(t, []string{"body", "cancel", "guard"}, order, "released in reverse order of acquisition, once")
}

// panickingBody is an upstream stream that shows a first line and then dies
// in a panic while being read. It remembers whether it was closed.
type panickingBody struct {
	sent   bool
	closed atomic.Bool
}

func (b *panickingBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "event: response.created\ndata: {}\n\n"), nil
	}
	panic("relay boom")
}

func (b *panickingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// A panic in the relay unwinds through the attempt. Everything the attempt
// had acquired by then is released on the way out — here the upstream body,
// which used to stay open until the request's own end collected it; the
// stream's context, the timers and a dispatch-guard slot go the same way.
func TestResponsesStream_APanicReleasesTheAttempt(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	body := &panickingBody{}
	prov := &responsesScriptedProvider{name: "raw-boom", respond: func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return body, 200, nil, nil
	}}
	f := newResponsesStreamFixture(t, responsesRouteSpec{name: prov.name, prov: prov, weight: 1, extra: `{"supports_responses":true}`})

	var panicked atomic.Bool
	r := gin.New()
	r.Use(func(c *gin.Context) {
		defer func() {
			if v := recover(); v != nil {
				panicked.Store(true)
				c.AbortWithStatus(http.StatusInternalServerError)
			}
		}()
		c.Next()
	})
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", f.h.HandleResponses)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi","stream":true}`)))

	require.True(t, panicked.Load(), "the relay panicked and the test's own recovery caught it")
	assert.True(t, body.closed.Load(), "the upstream body was closed on the way out")
	// The response header was sent before the relay started: the status stays
	// what it was, which is why nothing acquired may wait for the request's end.
	assert.Equal(t, http.StatusOK, w.Code)
}
