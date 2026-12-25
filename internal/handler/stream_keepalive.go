package handler

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// streamKeepAlive keeps a client's connection warm while the chain is still
// waiting for a stream's first frame, and remembers whether it had to.
//
// A stream's status and headers go out with its first frame: until then a
// failing chain is still answered with a status code, which is what SDKs retry
// on. But a proxy or load balancer in front of the gateway drops a connection
// that stays idle too long, and the wait can be a long one — an upstream
// thinking before its first token, a route that has to be failed over. So
// every server.stream_keepalive_interval spent waiting, the response is
// committed as a 200 stream (start sets its headers) and an SSE comment line —
// nothing a client parses — goes out. From then on the chain's failure can only
// be told in-band: each handler asks Committed and answers accordingly.
type streamKeepAlive struct {
	c         *gin.Context
	flusher   http.Flusher
	start     func(route *router.RouteResult)
	committed bool
}

func newStreamKeepAlive(c *gin.Context, start func(route *router.RouteResult)) *streamKeepAlive {
	k := &streamKeepAlive{c: c, start: start}
	k.flusher, _ = c.Writer.(http.Flusher)
	return k
}

// Committed reports whether the response already went out as a 200 stream.
func (k *streamKeepAlive) Committed() bool { return k.committed }

// ctx is the request's context carrying the keep-alive, for the chain to run
// with. Without a flusher (a test recorder) nothing is ever written.
func (k *streamKeepAlive) ctx() context.Context {
	if k.flusher == nil {
		return k.c.Request.Context()
	}
	return service.ContextWithStreamWaiting(k.c.Request.Context(), k.waiting)
}

// keepAliveLine is the line itself: a comment, nothing an SSE client parses —
// but a byte on the wire.
const keepAliveLine = ": keep-alive\n\n"

func (k *streamKeepAlive) waiting(route *router.RouteResult) {
	if !k.committed {
		k.start(route)
		k.committed = true
	}
	_, _ = fmt.Fprint(k.c.Writer, keepAliveLine) // best-effort: fails only when the client is gone
	k.flusher.Flush()
}

// keepRelayAlive is the same for a relay this package drives itself (the
// /v1/responses passthrough), which blocks reading the upstream: the lines
// come from a goroutine of their own, serialized with the relay's writes
// through the response writer. The response is already set up as a stream when
// it is called; the first line sends its status and headers.
func keepRelayAlive(c *gin.Context) (stop func()) {
	every := service.StreamKeepAliveInterval()
	inner := c.Writer
	if _, ok := inner.(http.Flusher); every <= 0 || !ok {
		return func() {}
	}
	w := &lockedResponseWriter{ResponseWriter: inner}
	c.Writer = w
	halt := startKeepAlivePump(w, every)
	return func() {
		halt()
		c.Writer = inner
	}
}

// startKeepAlivePump writes a keep-alive line to w every interval until the
// returned function is called — and has stopped writing by the time that
// returns.
func startKeepAlivePump(w *lockedResponseWriter, every time.Duration) (stop func()) {
	haltCh, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-haltCh:
				return
			case <-ticker.C:
				if w.keepAlive() != nil {
					return // nobody is listening
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(haltCh); <-done }) }
}

// lockedResponseWriter serializes the writes of two goroutines to one
// response: a relay reading the upstream, and the keep-alive writing while it
// waits.
type lockedResponseWriter struct {
	gin.ResponseWriter
	mu sync.Mutex
}

func (w *lockedResponseWriter) keepAlive() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ResponseWriter.WriteHeaderNow()
	if _, err := w.ResponseWriter.Write([]byte(keepAliveLine)); err != nil {
		return err
	}
	w.ResponseWriter.Flush()
	return nil
}

func (w *lockedResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseWriter.Write(p)
}

func (w *lockedResponseWriter) WriteString(s string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseWriter.WriteString(s)
}

func (w *lockedResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ResponseWriter.WriteHeader(code)
}

func (w *lockedResponseWriter) WriteHeaderNow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *lockedResponseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ResponseWriter.Flush()
}

// noteFallbackStream tells, in a comment line, what the headers would have
// told had they not gone out with a keep-alive before the route was known:
// which model served the request and how many routes were tried before it.
func (k *streamKeepAlive) noteFallbackStream(servedModel string, fallbackCount int) {
	if !k.committed || fallbackCount == 0 || servedModel == "" {
		return
	}
	model := strings.NewReplacer("\r", " ", "\n", " ").Replace(servedModel)
	_, _ = fmt.Fprintf(k.c.Writer, ": x-crosslink-fallback-model: %s\n: x-crosslink-fallback-count: %d\n\n", model, fallbackCount) // best-effort client write
}
