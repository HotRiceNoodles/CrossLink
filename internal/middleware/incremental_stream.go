package middleware

import (
	"context"
	"strings"

	"github.com/crosslink/internal/guardrail"
	"github.com/gin-gonic/gin"
)

// installIncrementalStream is shared by gateway and admin/playground routes.
// Only SSE bodies are intercepted; JSON errors and non-stream responses retain
// their normal encoding. The original Gin writer remains owned by this request.
func installIncrementalStream(c *gin.Context, svc *guardrail.GuardrailService, meta guardrail.CheckRequest) (func(), error) {
	stream, err := svc.NewResponseStream(c.Request.Context(), meta)
	if err != nil {
		return nil, err
	}
	if stream.Fallback {
		stream.Close()
		c.Header("X-Guardrail-Stream-Mode", "strict")
		c.Header("X-Guardrail-Stream-Fallback", "unsupported_engine")
		return func() {}, nil
	}
	ctx, cancel := context.WithCancel(context.WithValue(c.Request.Context(), guardrail.CtxKeyIncremental, true))
	c.Request = c.Request.WithContext(ctx)
	c.Header("X-Guardrail-Stream-Mode", "incremental")
	c.Header("X-Guardrail-Stream-Hold", strings.Join(stream.HoldReasons(), ","))
	original := c.Writer
	// The gate reports a write to the client that failed as a failure of its
	// own, like a verdict on the content; it writes through the tracker, which
	// tells the two apart (see StreamStoppedByGate).
	client := &clientWriteTracker{ResponseWriter: original}
	w := &incrementalResponseWriter{ResponseWriter: original, c: c, cancel: cancel, client: client}
	w.gate = guardrail.NewIncrementalSSEWriter(c.Request.Context(), stream, client, original.Flush)
	c.Writer = w
	return func() {
		defer cancel()
		if w.active {
			_ = w.gate.Close()
			w.observe()
		} else {
			stream.Close()
		}
		c.Writer = original
	}, nil
}

type incrementalResponseWriter struct {
	gin.ResponseWriter
	c      *gin.Context
	gate   *guardrail.IncrementalSSEWriter
	active bool
	cancel context.CancelFunc
	client *clientWriteTracker
}

// clientWriteTracker is the client's response writer as the output gate writes
// through it: it notes whether a write to the client failed.
type clientWriteTracker struct {
	gin.ResponseWriter
	failed bool
}

func (w *clientWriteTracker) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.failed = true
	}
	return n, err
}

func (w *clientWriteTracker) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	if err != nil {
		w.failed = true
	}
	return n, err
}

// streamStoppedByGateKey marks a request whose stream the incremental output
// gate ended (see StreamStoppedByGate).
const streamStoppedByGateKey = "guardrail_stream_stopped"

// StreamStoppedByGate says whether the incremental output gate ended this
// request's stream: the answer tripped a response rule, could not be
// inspected, or overran one of the gate's limits. From then on the handler's
// writes fail and its request is cancelled — which reads like a client that
// left; this says it was not. A stream that broke because the client left is
// not the gate's doing, and is not marked: either a write to the client
// failed, or the request was already cancelled when the next frame came up
// for inspection — the gate reports that as a failure of its own too.
func StreamStoppedByGate(c *gin.Context) bool { return c.GetBool(streamStoppedByGateKey) }

func (w *incrementalResponseWriter) Write(p []byte) (int, error) {
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		return w.ResponseWriter.Write(p)
	}
	w.active = true
	n, err := w.gate.Write(p)
	w.observe()
	if err != nil && w.cancel != nil {
		// The gate's own cancel comes after this, so a request that is already
		// cancelled here was cancelled from outside: the client left.
		if !w.client.failed && w.c.Request.Context().Err() == nil {
			w.c.Set(streamStoppedByGateKey, true)
		}
		w.cancel()
	}
	return n, err
}
func (w *incrementalResponseWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
func (w *incrementalResponseWriter) Flush()                            { w.ResponseWriter.Flush() }

// WriteGatewayEvent writes a frame the gateway itself produces — not upstream
// content — straight to the client. The console's usage block is one: it is
// written after the upstream's stream is over, and the relay refuses anything
// that follows the terminal event.
func (w *incrementalResponseWriter) WriteGatewayEvent(s string) (int, error) {
	return w.ResponseWriter.WriteString(s)
}
func (w *incrementalResponseWriter) observe() {
	if result := w.gate.Result; result != nil {
		w.c.Set("guardrail_triggered", true)
		w.c.Set("guardrail_rule", result.RuleName)
		setSecurityEvent(w.c, result, "")
	}
}
