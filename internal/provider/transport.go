package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/guardrail"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const (
	defaultMaxConnsPerHost       = 200
	defaultMaxIdleConnsPerHost   = 20
	defaultMaxIdleConns          = 400
	defaultIdleConnTimeout       = 90 * time.Second
	defaultResponseHeaderTimeout = 60 * time.Second
	defaultSSRFDialTimeout       = 30 * time.Second
)

// outboundSSRFGuard gates whether provider outbound transports apply SSRF
// filtering (loopback/private/link-local blocked, DNS-rebinding-safe). It is
// secure-by-default (true) in production builds. Tests flip it false via TestMain
// so they can target httptest servers on the loopback interface; _test.go files
// are excluded from production binaries, so this is never disabled in deployment.
var outboundSSRFGuard = true

// SetOutboundSSRFGuardForTest toggles the SSRF dialer guard. It exists for
// cross-package tests (e.g. service's four-way acceptance matrix) that drive
// REAL adapters against loopback httptest upstreams — the same accommodation
// this package's own TestMain makes. Call it only from TestMain, before any
// provider is constructed (wrapping happens at construction time). Production
// code must never call it.
func SetOutboundSSRFGuardForTest(v bool) { outboundSSRFGuard = v }

// outboundTransports tracks every SSRF-guarded outbound *http.Transport so a
// policy swap can drop the idle connections the previous, wider allowlist
// admitted (revocation must not be bypassed by connection-pool reuse). Each
// new transport registers itself; the single guardrail observer closes all
// idle pooled connections after every ApplyInternalAllowlist. Busy
// connections are never touched — in-flight requests run to completion by
// design. Note: none of these transports negotiates HTTP/2 — the stream
// transport pins http/1.1 via NextProtos, and the default transport uses a
// custom TLS dialer without ForceAttemptHTTP2, which disables Go's
// automatic h2 upgrade — so there is no multiplexing path that could carry
// NEW requests over a connection dialed under an old policy; if h2 is ever
// enabled here, revocation semantics must be re-evaluated.
var (
	outboundTransportsMu sync.Mutex
	outboundTransports   []*http.Transport
	outboundObserverOnce sync.Once
)

func registerOutboundTransport(t *http.Transport) {
	outboundObserverOnce.Do(func() {
		guardrail.OnInternalAllowlistApply(func() {
			outboundTransportsMu.Lock()
			ts := make([]*http.Transport, len(outboundTransports))
			copy(ts, outboundTransports)
			outboundTransportsMu.Unlock()
			for _, tr := range ts {
				tr.CloseIdleConnections()
			}
		})
	})
	outboundTransportsMu.Lock()
	outboundTransports = append(outboundTransports, t)
	outboundTransportsMu.Unlock()
}

// CloseIdleOutboundConnections closes all idle pooled outbound connections.
// Exposed for tests and operational tooling; the allowlist publish path
// invokes it automatically via the guardrail observer.
func CloseIdleOutboundConnections() {
	outboundTransportsMu.Lock()
	ts := make([]*http.Transport, len(outboundTransports))
	copy(ts, outboundTransports)
	outboundTransportsMu.Unlock()
	for _, tr := range ts {
		tr.CloseIdleConnections()
	}
}

// maxConnsPerHostOverride scales the per-host connection cap above the
// conservative default. Concurrent streams to one upstream host are capped by
// MaxConnsPerHost; at high concurrency (thousands of simultaneous
// generations) requests queue on the pool and first-token latency inflates —
// observed in load testing as linear TTFB growth past 200 concurrent streams
// per provider. Wired from gateway.upstream_max_conns_per_host at startup.
var maxConnsPerHostOverride atomic.Int32 // 0 = use default

// SetMaxConnsPerHost overrides the per-host upstream connection cap for
// transports created after this call (non-positive resets to the default).
func SetMaxConnsPerHost(n int) {
	if n <= 0 {
		maxConnsPerHostOverride.Store(0)
		return
	}
	maxConnsPerHostOverride.Store(int32(n))
}

func effectiveMaxConnsPerHost() int {
	if n := int(maxConnsPerHostOverride.Load()); n > 0 {
		return n
	}
	return defaultMaxConnsPerHost
}

// maxIdleConnsPerHostOverride / maxIdleConnsOverride make the upstream idle
// pool configurable (gateway.upstream_max_idle_conns_per_host /
// _max_idle_conns). The hardcoded defaults (20 per host, 400 total) caused
// measurable connection churn at high stream-completion rates: released
// conns beyond the idle cap are closed immediately (~111 closes/s at
// 1200 concurrent streams, saturating a 16,384-port ephemeral range in
// ~100s — r12c/r13 evidence). Deployments running thousands of concurrent
// streams per upstream should raise the per-host idle cap to roughly their
// steady concurrent-stream count so released conns are REUSED instead of
// closed-and-redialed. 0 = keep the defaults.
var (
	maxIdleConnsPerHostOverride atomic.Int32
	maxIdleConnsOverride        atomic.Int32
)

// SetMaxIdleConnsPerHost overrides the upstream idle pool sizes for transports
// created after this call (non-positive resets to the defaults).
func SetMaxIdleConns(perHost, total int) {
	if perHost <= 0 {
		perHost = defaultMaxIdleConnsPerHost
	}
	if total <= 0 {
		total = defaultMaxIdleConns
	}
	maxIdleConnsPerHostOverride.Store(int32(perHost))
	maxIdleConnsOverride.Store(int32(total))
}

func effectiveIdleConnsPerHost() int {
	if n := int(maxIdleConnsPerHostOverride.Load()); n > 0 {
		return n
	}
	return defaultMaxIdleConnsPerHost
}

func effectiveIdleConns() int {
	if n := int(maxIdleConnsOverride.Load()); n > 0 {
		return n
	}
	return defaultMaxIdleConns
}

// upstreamProxyURL is the proxy every upstream request is sent through, when
// the deployment names one (gateway.upstream_proxy). The gateway deliberately
// does not read HTTPS_PROXY, HTTP_PROXY and NO_PROXY: those are set for whatever
// else runs on the host, and a gateway that quietly started sending its
// upstream traffic through them on upgrade — or failing because the outbound
// dialer refused the proxy's address — would be a surprise. A proxy is opted
// into.
//
// With one, the outbound dialer (the SSRF-safe one in production) judges the
// proxy's address, not the upstream's: the proxy is what resolves and reaches
// the upstream. An internal proxy has to be admitted by
// gateway.internal_allow_cidrs like any other internal address.
var upstreamProxyURL atomic.Pointer[url.URL]

// SetUpstreamProxy names the proxy for upstream requests: an http, https,
// socks5 or socks5h URL, with or without a user:password. Empty sends requests
// direct. Transports take the proxy as they are built, so it has to be set
// before the first provider is constructed (app startup does, and config
// validation rejects a value that is not such a URL).
func SetUpstreamProxy(raw string) error {
	u, err := parseUpstreamProxy(raw)
	if err != nil {
		return err
	}
	upstreamProxyURL.Store(u)
	return nil
}

// parseUpstreamProxy is the proxy a configuration value names: nil for none.
func parseUpstreamProxy(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("upstream proxy: %w", err)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("upstream proxy: want an http, https or socks5 URL, got %q", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("upstream proxy: no host in %q", raw)
	}
	return u, nil
}

// applyUpstreamProxy sends the transport's requests through the configured
// proxy, if one is.
func applyUpstreamProxy(t *http.Transport) { applyProxy(t, upstreamProxyURL.Load()) }

// applyProxy is applyUpstreamProxy for a given proxy. Through a proxy the TLS
// handshake with an https upstream is Go's own rather than the custom TLS
// dialer's, so HTTP/1.1 is pinned there too: no transport here negotiates
// HTTP/2 (see outboundTransports).
func applyProxy(t *http.Transport, u *url.URL) {
	if u == nil {
		return
	}
	t.Proxy = http.ProxyURL(u)
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	}
}

func newStreamTransport() *http.Transport {
	t := &http.Transport{
		MaxConnsPerHost:       effectiveMaxConnsPerHost(),
		MaxIdleConns:          effectiveIdleConns(),
		MaxIdleConnsPerHost:   effectiveIdleConnsPerHost(),
		IdleConnTimeout:       defaultIdleConnTimeout,
		ResponseHeaderTimeout: defaultResponseHeaderTimeout,
	}
	if outboundSSRFGuard {
		t.DialContext = guardrail.NewSSRFSafeDialer(defaultSSRFDialTimeout)
		t.DialTLSContext = guardrail.NewSSRFSafeTLSDialer(defaultSSRFDialTimeout, &tls.Config{NextProtos: []string{"http/1.1"}})
	} else {
		t.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialer := &tls.Dialer{Config: &tls.Config{NextProtos: []string{"http/1.1"}}}
			return dialer.DialContext(ctx, network, addr)
		}
	}
	applyUpstreamProxy(t)
	registerOutboundTransport(t)
	return t
}

func newDefaultTransport() *http.Transport {
	t := &http.Transport{
		MaxConnsPerHost:     effectiveMaxConnsPerHost(),
		MaxIdleConns:        effectiveIdleConns(),
		MaxIdleConnsPerHost: effectiveIdleConnsPerHost(),
		IdleConnTimeout:     defaultIdleConnTimeout,
	}
	if outboundSSRFGuard {
		t.DialContext = guardrail.NewSSRFSafeDialer(defaultSSRFDialTimeout)
		t.DialTLSContext = guardrail.NewSSRFSafeTLSDialer(defaultSSRFDialTimeout, nil)
	}
	applyUpstreamProxy(t)
	registerOutboundTransport(t)
	return t
}

// ── Transport factory functions ──

// newWrappedTransport wraps base with otelhttp then debugTransport, and puts
// the upstream header/User-Agent override OUTERMOST: it must rewrite the
// request before debugTransport captures it, or the debug view shows headers
// that never reached the wire.
func newWrappedTransport(base http.RoundTripper) http.RoundTripper {
	wrapped := otelhttp.NewTransport(base)
	return &headerOverrideTransport{base: &debugTransport{base: wrapped}}
}

func newDefaultClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: guardrail.BlockInternalRedirect,
		Transport:     newWrappedTransport(newDefaultTransport()),
	}
}

func newStreamClient() *http.Client {
	return &http.Client{
		CheckRedirect: guardrail.BlockInternalRedirect,
		Transport:     newWrappedTransport(newStreamTransport()),
	}
}

// ── debugTransport ──

// debugTransport intercepts upstream HTTP calls when debug mode is enabled.
// It reads the UpstreamCollector from the request context; if nil, it passes
// through with zero overhead.
type debugTransport struct {
	base http.RoundTripper
}

func (t *debugTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	collector := upstream.UpstreamCollectorFromContext(req.Context())
	tap := upstream.RequestIDTapFromContext(req.Context())
	if collector == nil {
		if tap == nil {
			return t.base.RoundTrip(req)
		}
		// No debug collection, but the request-id tap is installed (every
		// gateway request carries one): capture without any of the debug
		// buffering work.
		resp, err := t.base.RoundTrip(req)
		if err == nil {
			tap.Capture(resp.Header)
		}
		return resp, err
	}

	start := time.Now()
	call := upstream.UpstreamCall{
		Method:     req.Method,
		Path:       req.URL.Path,
		BaseURL:    req.URL.Scheme + "://" + req.URL.Host,
		ReqHeaders: upstream.RedactHeaders(req.Header),
		Provider:   upstream.ProviderNameFromContext(req.Context()),
		Model:      upstream.ProviderModelFromContext(req.Context()),
		Attempt:    AttemptFromContext(req.Context()),
		IsFallback: upstream.IsFallbackFromContext(req.Context()),
	}
	call.IsRetry = call.Attempt > 1

	// Capture request body: full-read-then-truncate
	if req.Body != nil {
		reqBody, _ := io.ReadAll(io.LimitReader(req.Body, 10*1024*1024))
		if len(reqBody) > upstream.UpstreamBodyLimit {
			call.ReqBody = reqBody[:upstream.UpstreamBodyLimit]
		} else {
			call.ReqBody = reqBody
		}
		req.Body = io.NopCloser(bytes.NewReader(reqBody))
	}

	resp, err := t.base.RoundTrip(req)
	call.Duration = time.Since(start)

	if err != nil {
		call.Error = err.Error()
		collector.Add(call)
		return nil, err
	}

	// Same tap contract with the collector attached; nil tap (debug-only
	// requests without the gateway middleware) is a no-op.
	tap.Capture(resp.Header)

	call.StatusCode = resp.StatusCode
	call.RespHeaders = upstream.RedactHeaders(resp.Header)

	// Capture response body
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		// Streaming: wrap body with captureReadCloser
		wrapper := &captureReadCloser{
			source: resp.Body,
			limit:  upstream.StreamBodyLimit,
		}
		wrapper.onClose = func() {
			call.RespBody = bytes.Clone(wrapper.buf.Bytes())
			collector.Add(call)
		}
		resp.Body = wrapper
	} else {
		// Non-streaming: full-read-then-truncate, restore body
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
		if len(body) > upstream.UpstreamBodyLimit {
			call.RespBody = body[:upstream.UpstreamBodyLimit]
		} else {
			call.RespBody = body
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		collector.Add(call)
	}

	return resp, nil
}

// ── captureReadCloser ──

// captureReadCloser wraps an io.ReadCloser to capture the first `limit` bytes
// during reads. The onClose callback is invoked when Close() is called.
// Thread-safe for concurrent Read/Close (e.g. OpenAI's context-cancel goroutine).
type captureReadCloser struct {
	source   io.ReadCloser
	buf      bytes.Buffer
	limit    int
	captured int
	mu       sync.Mutex
	closed   bool
	onClose  func()
}

func (c *captureReadCloser) Read(p []byte) (int, error) {
	n, err := c.source.Read(p) // outside mutex: network I/O, may block
	if n > 0 {
		c.mu.Lock()
		if c.captured < c.limit {
			toCapture := n
			if remaining := c.limit - c.captured; toCapture > remaining {
				toCapture = remaining
			}
			c.buf.Write(p[:toCapture])
			c.captured += toCapture
		}
		c.mu.Unlock()
	}
	return n, err // NEVER modify n or err
}

func (c *captureReadCloser) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	err := c.source.Close()
	if c.onClose != nil {
		c.onClose()
	}
	return err
}
