package upstream

import (
	"context"
	"net/http"
	"strings"
	"sync"
)

// UpstreamCollector is a thread-safe collector for upstream HTTP call records.
type UpstreamCollector struct {
	mu         sync.Mutex
	calls      []UpstreamCall
	totalBytes int
}

// Add adds an upstream call record.
// When UpstreamTotalLimit is exceeded, bodies are cleared but metadata is preserved.
func (c *UpstreamCollector) Add(call UpstreamCall) {
	c.mu.Lock()
	defer c.mu.Unlock()

	callBytes := len(call.ReqBody) + len(call.RespBody)
	if c.totalBytes+callBytes > UpstreamTotalLimit {
		call.ReqBody = nil
		call.RespBody = nil
	} else {
		c.totalBytes += callBytes
	}
	c.calls = append(c.calls, call)
}

// Calls returns a snapshot of all collected upstream calls.
func (c *UpstreamCollector) Calls() []UpstreamCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := make([]UpstreamCall, len(c.calls))
	copy(result, c.calls)
	return result
}

// ── Collector context injection ──

type upstreamCollectorKey struct{}

func WithUpstreamCollector(ctx context.Context, c *UpstreamCollector) context.Context {
	return context.WithValue(ctx, upstreamCollectorKey{}, c)
}

func UpstreamCollectorFromContext(ctx context.Context) *UpstreamCollector {
	c, _ := ctx.Value(upstreamCollectorKey{}).(*UpstreamCollector)
	return c
}

// ── Sensitive header redaction ──

var sensitiveHeaders = []string{
	"Authorization",
	"X-Api-Key",
	"X-Replay-Token", // single-use replay credential (middleware/replay.go); redact for the rare pre-Auth abort case where it is still live
	"Cookie",
	"Set-Cookie",
	"Proxy-Authorization",
}

// sensitiveHeaderSuffixes covers credential headers outside the fixed list:
// Azure OpenAI sends its key as `Api-Key`, which does NOT canonicalize to
// `X-Api-Key`, so a name-based list alone let the upstream key reach the
// debug buffer (and the admin API serving it).
var sensitiveHeaderSuffixes = []string{"-Api-Key", "-Auth-Token", "-Security-Token"}

func isSensitiveHeader(key string) bool {
	canonical := http.CanonicalHeaderKey(key)
	for _, name := range sensitiveHeaders {
		if canonical == http.CanonicalHeaderKey(name) {
			return true
		}
	}
	for _, suffix := range sensitiveHeaderSuffixes {
		// Prefixed names (`X-Api-Key`) and the bare name (`Api-Key`) alike.
		if strings.HasSuffix(canonical, suffix) || canonical == suffix[1:] {
			return true
		}
	}
	return false
}

// RedactHeaders returns a copy of h with sensitive headers removed.
func RedactHeaders(h http.Header) http.Header {
	clone := h.Clone()
	for key := range clone {
		if isSensitiveHeader(key) {
			clone.Del(key)
		}
	}
	return clone
}

// ── M0 param-strip audit sink ──

// ParamStrip records one version-rule strip (M0 sampling tiers) for the
// usage-log audit trail: which provider+API version dropped which parameter
// and why. Rejections already surface through the typed error path
// (client response + usage error stage); strips ride this sink so the audit
// row can carry them too.
type ParamStrip struct {
	Provider   string `json:"provider"`
	APIVersion string `json:"api_version,omitempty"`
	Param      string `json:"param"`
	Reason     string `json:"reason"` // "default" | "compat_strip"
}

type stripSinkKey struct{}

// WithStripSink returns a context whose strips land in the given slice. The
// caller owns the slice; the gateway attaches one per fallback attempt.
func WithStripSink(ctx context.Context, sink *[]ParamStrip) context.Context {
	return context.WithValue(ctx, stripSinkKey{}, sink)
}

// RecordParamStrip appends s to the context's strip sink. No sink (direct
// adapter calls, tests, probes) → no-op: recording must never fail a request.
func RecordParamStrip(ctx context.Context, s ParamStrip) {
	if ctx == nil {
		return
	}
	if sink, ok := ctx.Value(stripSinkKey{}).(*[]ParamStrip); ok && sink != nil {
		*sink = append(*sink, s)
	}
}
