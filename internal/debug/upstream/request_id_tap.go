package upstream

import (
	"context"
	"net/http"
	"strings"
	"sync"
)

// MaxRequestIDLen matches usage_logs.upstream_request_id (size:128): longer
// upstream values are truncated so a capture can never overflow the column.
const MaxRequestIDLen = 128

// requestIDHeaders are the upstream response headers that may carry the
// upstream's request id, in priority order: the first non-empty value wins.
// Names must be the canonical MIME forms — http.Header.Get canonicalizes
// before lookup, so any wire casing of the same header is found.
var requestIDHeaders = []string{
	"X-Request-Id",
	"Request-Id",
	"X-Amzn-Requestid",
	"X-Amzn-Request-Id",
	"X-Ms-Request-Id",
	"Apim-Request-Id",
}

// RequestIDTap hands the request id of the upstream response back to the
// caller that made the call: the transport captures, the handler reads. It
// rides the request context — every upstream attempt of the request (retries
// and fallbacks each get their own RoundTrip) captures into the same tap, and
// the LAST successful attempt of a request decides the recorded id. It works
// whether or not debug mode is on: unlike the debug collector the tap is not
// a diagnostic, it feeds the usage row's upstream_request_id.
type RequestIDTap struct {
	mu sync.Mutex
	id string
}

// NewRequestIDTap returns an empty tap.
func NewRequestIDTap() *RequestIDTap { return &RequestIDTap{} }

type requestIDTapKey struct{}

func WithRequestIDTap(ctx context.Context, tap *RequestIDTap) context.Context {
	return context.WithValue(ctx, requestIDTapKey{}, tap)
}

// RequestIDTapFromContext returns the request's tap, or nil when none was
// installed (probes, direct adapter calls).
func RequestIDTapFromContext(ctx context.Context) *RequestIDTap {
	if ctx == nil {
		return nil
	}
	tap, _ := ctx.Value(requestIDTapKey{}).(*RequestIDTap)
	return tap
}

// Capture records the request id carried by an upstream response,
// superseding any earlier capture (no recognized header → keep the previous
// id: an attempt that answered without one must not erase its predecessor).
// Nil tap or nil header → no-op.
func (t *RequestIDTap) Capture(h http.Header) {
	if t == nil || h == nil {
		return
	}
	for _, name := range requestIDHeaders {
		v := strings.TrimSpace(h.Get(name))
		if v == "" {
			continue
		}
		if len(v) > MaxRequestIDLen {
			v = v[:MaxRequestIDLen]
		}
		t.mu.Lock()
		t.id = v
		t.mu.Unlock()
		return
	}
}

// ID returns the captured request id ("" = nothing captured yet).
func (t *RequestIDTap) ID() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.id
}
