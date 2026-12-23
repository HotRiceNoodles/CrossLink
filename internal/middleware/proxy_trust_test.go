package middleware

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func proxyTrustEngine(trustedProxies []string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	_ = r.SetTrustedProxies(trustedProxies)
	r.Use(ObserveProxyTrust())
	r.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func serveFrom(r *gin.Engine, remote string, headers map[string]string) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	host := remote
	if strings.Contains(remote, ":") {
		host = "[" + remote + "]" // RemoteAddr brackets IPv6
	}
	req.RemoteAddr = host + ":5555"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(httptest.NewRecorder(), req)
}

// Not parallel: every case resets the package-level latch. A proxy on a
// loopback or private address whose forwarding header ClientIP() ignored is
// the compose ingress with server.trusted_proxies unset.
func TestObserveProxyTrust_LatchesBehindUntrustedProxy(t *testing.T) {
	cases := []struct {
		name    string
		remote  string
		headers map[string]string
	}{
		{"private peer with X-Forwarded-For", "172.28.0.3", map[string]string{"X-Forwarded-For": "203.0.113.5, 172.28.0.3"}},
		{"loopback peer with X-Real-IP", "127.0.0.1", map[string]string{"X-Real-IP": "203.0.113.5"}},
		{"IPv6 loopback peer", "::1", map[string]string{"X-Forwarded-For": "2001:db8::5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxiedUntrusted.Store(false)
			serveFrom(proxyTrustEngine(nil), tc.remote, tc.headers)
			if !ProxiedUntrustedSeen() {
				t.Fatal("latch not set behind an untrusted proxy")
			}
		})
	}
}

func TestObserveProxyTrust_IgnoresOtherTraffic(t *testing.T) {
	cases := []struct {
		name    string
		remote  string
		headers map[string]string
	}{
		// A public peer forwarding X-Forwarded-For is as likely a client
		// spoofing its address as a proxy.
		{"public peer with X-Forwarded-For", "198.51.100.7", map[string]string{"X-Forwarded-For": "203.0.113.5"}},
		{"private peer without forwarding header", "172.28.0.3", nil},
		{"private peer with junk X-Forwarded-For", "172.28.0.3", map[string]string{"X-Forwarded-For": "not-an-ip"}},
		{"private peer with partly junk X-Forwarded-For", "172.28.0.3", map[string]string{"X-Forwarded-For": "203.0.113.5, unknown"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxiedUntrusted.Store(false)
			serveFrom(proxyTrustEngine(nil), tc.remote, tc.headers)
			if ProxiedUntrustedSeen() {
				t.Fatal("latch set without an untrusted proxy")
			}
		})
	}
}

// With the proxy in server.trusted_proxies, ClientIP() takes the header and
// clients are told apart — nothing to report.
func TestObserveProxyTrust_TrustedProxyIsNotFlagged(t *testing.T) {
	proxiedUntrusted.Store(false)
	serveFrom(proxyTrustEngine([]string{"172.28.0.0/24"}), "172.28.0.3",
		map[string]string{"X-Forwarded-For": "203.0.113.5"})
	if ProxiedUntrustedSeen() {
		t.Fatal("latch set although the proxy is trusted")
	}
}

func TestObserveProxyTrust_LatchesOnce(t *testing.T) {
	proxiedUntrusted.Store(false)
	r := proxyTrustEngine(nil)
	serveFrom(r, "172.28.0.3", map[string]string{"X-Forwarded-For": "203.0.113.5"})
	// Traffic that would not latch on its own must not clear it either.
	serveFrom(r, "198.51.100.7", nil)
	if !ProxiedUntrustedSeen() {
		t.Fatal("latch cleared by later direct traffic")
	}
}

func cookieContext(t *testing.T, remote string, tlsOn bool, forwardedProto string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remote + ":5555"
	if tlsOn {
		req.TLS = &tls.ConnectionState{}
	}
	if forwardedProto != "" {
		req.Header.Set("X-Forwarded-Proto", forwardedProto)
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	return c
}

// Not parallel: each case replaces the package-level trusted-proxy mirror.
// Browsers drop Secure cookies on plain-HTTP origins, so the flag must follow
// the scheme the browser spoke and nothing a client can type.
func TestCookieSecure_FollowsTheBrowserScheme(t *testing.T) {
	t.Cleanup(func() { _ = SetTrustedProxies(nil) })
	cases := []struct {
		name    string
		trusted []string
		remote  string
		tls     bool
		xfp     string
		want    bool
	}{
		{"direct TLS", nil, "203.0.113.5", true, "", true},
		{"direct HTTP", nil, "203.0.113.5", false, "", false},
		// From an untrusted peer the header is client input.
		{"untrusted proxy claims https", nil, "172.28.0.3", false, "https", false},
		{"trusted proxy forwards https", []string{"172.28.0.0/24"}, "172.28.0.3", false, "https", true},
		{"trusted proxy, first hop is https", []string{"172.28.0.0/24"}, "172.28.0.3", false, " https , http", true},
		{"trusted proxy, HTTP deployment", []string{"172.28.0.0/24"}, "172.28.0.3", false, "http", false},
		{"trusted proxy without the header", []string{"172.28.0.0/24"}, "172.28.0.3", false, "", false},
		{"single-IP trusted proxy", []string{"172.28.0.3"}, "172.28.0.3", false, "https", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := SetTrustedProxies(tc.trusted); err != nil {
				t.Fatalf("SetTrustedProxies: %v", err)
			}
			if got := CookieSecure(cookieContext(t, tc.remote, tc.tls, tc.xfp)); got != tc.want {
				t.Fatalf("CookieSecure() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSetTrustedProxies(t *testing.T) {
	t.Cleanup(func() { _ = SetTrustedProxies(nil) })
	if err := SetTrustedProxies([]string{"172.28.0.0/24", "::1"}); err != nil {
		t.Fatalf("SetTrustedProxies: %v", err)
	}
	if !IsTrustedProxy(net.ParseIP("172.28.0.9")) || !IsTrustedProxy(net.ParseIP("::1")) {
		t.Fatal("trusted entries not recognised")
	}
	if IsTrustedProxy(net.ParseIP("172.29.0.1")) || IsTrustedProxy(nil) {
		t.Fatal("untrusted address recognised")
	}
	// A bad entry is refused and changes nothing: never more trust than before.
	if err := SetTrustedProxies([]string{"172.28.0.0/24", "not-an-address"}); err == nil {
		t.Fatal("invalid entry accepted")
	}
	if !IsTrustedProxy(net.ParseIP("172.28.0.9")) {
		t.Fatal("refused list changed the trusted set")
	}
	if err := SetTrustedProxies([]string{"10.0.0.0/8", "10.1.0.0/16"}); err != nil {
		t.Fatalf("SetTrustedProxies: %v", err)
	}
	if IsTrustedProxy(net.ParseIP("172.28.0.9")) {
		t.Fatal("previous list survived a replace")
	}
}
