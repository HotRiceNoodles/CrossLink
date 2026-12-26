package provider

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The proxy is a setting the deployment opts into. These tests never point the
// package-wide one anywhere (the two SetUpstreamProxy calls only clear it, or
// fail to set it), so transports other tests build in parallel are not
// affected: they parse a value and apply it to transports of their own.

func TestParseUpstreamProxy(t *testing.T) {
	t.Parallel()

	u, err := parseUpstreamProxy("  ")
	require.NoError(t, err)
	assert.Nil(t, u, "nothing configured: direct")

	for _, raw := range []string{"http://proxy.internal:3128", "http://user:pass@proxy.internal:3128", "https://proxy.internal:3128", "socks5://proxy.internal:1080", "socks5h://proxy.internal:1080", "  http://proxy.internal:3128  "} {
		u, err := parseUpstreamProxy(raw)
		require.NoError(t, err, raw)
		require.NotNil(t, u, raw)
		assert.Equal(t, "proxy.internal", u.Hostname(), raw)
	}
	for _, raw := range []string{"proxy.internal:3128", "ftp://proxy.internal:21", "http://", "http://[::1"} {
		_, err := parseUpstreamProxy(raw)
		require.Error(t, err, raw)
	}

	// The package-wide setting follows the same rule, and empty clears it.
	require.NoError(t, SetUpstreamProxy(""))
	assert.Nil(t, upstreamProxyURL.Load())
	require.Error(t, SetUpstreamProxy("ftp://proxy.internal:21"))
}

// With a proxy, an upstream request reaches the proxy, not the upstream: for
// a plain-http upstream an HTTP proxy receives the request itself, in its
// absolute form. Without one the same request goes direct.
func TestUpstreamTransport_WithAProxyRequestsGoThroughIt(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seen []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.String()+" host="+r.Host)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"via":"proxy"}`)
	}))
	t.Cleanup(proxy.Close)

	u, err := parseUpstreamProxy(proxy.URL)
	require.NoError(t, err)

	for name, build := range map[string]func() *http.Transport{"default": newDefaultTransport, "stream": newStreamTransport} {
		base := build()
		applyProxy(base, u)
		client := &http.Client{Transport: newWrappedTransport(base), Timeout: 5 * time.Second}
		resp, err := client.Get("http://upstream.example/v1/models")
		require.NoError(t, err, name)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err, name)
		assert.Equal(t, `{"via":"proxy"}`, string(body), name)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 2)
	for _, line := range seen {
		assert.Equal(t, "http://upstream.example/v1/models host=upstream.example", line, "the proxy got the absolute URL; the upstream was never dialled")
	}
}

// Through a proxy the TLS handshake with an https upstream is Go's own, not
// the custom TLS dialer's: HTTP/1.1 is pinned there too.
func TestUpstreamTransport_ProxyPinsHTTP11(t *testing.T) {
	t.Parallel()

	u, err := parseUpstreamProxy("http://proxy.internal:3128")
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://upstream.example/v1/chat/completions", nil)
	require.NoError(t, err)
	for name, build := range map[string]func() *http.Transport{"default": newDefaultTransport, "stream": newStreamTransport} {
		plain := build()
		assert.Nil(t, plain.Proxy, name+": no proxy configured, a new transport is direct")
		assert.Nil(t, plain.TLSClientConfig, name)

		proxied := build()
		applyProxy(proxied, u)
		got, err := proxied.Proxy(req)
		require.NoError(t, err, name)
		assert.Equal(t, "http://proxy.internal:3128", got.String(), name)
		require.NotNil(t, proxied.TLSClientConfig, name)
		assert.Equal(t, []string{"http/1.1"}, proxied.TLSClientConfig.NextProtos, name)

		// A TLS config of the transport's own is left as it is.
		own := &tls.Config{}
		custom := &http.Transport{TLSClientConfig: own}
		applyProxy(custom, u)
		assert.Same(t, own, custom.TLSClientConfig)
	}
}
