package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRateLimitAddr(t *testing.T) {
	cases := []struct{ name, ip, want string }{
		{"IPv4", "203.0.113.7", "203.0.113.7"},
		{"IPv4 written as v6 is the same client", "::ffff:203.0.113.7", "203.0.113.7"},
		{"IPv6 keeps its /64", "2001:db8:1:2:3:4:5:6", "2001:db8:1:2::/64"},
		{"another address in the /64 is the same bucket", "2001:db8:1:2::abcd", "2001:db8:1:2::/64"},
		{"the next /64 is another bucket", "2001:db8:1:3::1", "2001:db8:1:3::/64"},
		{"IPv6 loopback", "::1", "::/64"},
		{"zone is dropped", "fe80::1%eth0", "fe80::/64"},
		{"not an address", "unknown", "unknown"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rateLimitAddr(tc.ip); got != tc.want {
				t.Fatalf("rateLimitAddr(%q) = %q, want %q", tc.ip, got, tc.want)
			}
		})
	}
}

// An IPv6 client cannot escape a per-address limit by cycling addresses
// inside its /64: the login limiter counts the prefix, as it counts an IPv4
// address.
func TestLoginRateLimit_IPv6CountsTheSlash64(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(LoginRateLimit(rdb, 1, time.Minute, "login"))
	r.POST("/login", func(c *gin.Context) { c.Status(http.StatusUnauthorized) })

	post := func(remote string) int {
		req := httptest.NewRequest(http.MethodPost, "/login", nil)
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := post("[2001:db8:aa:bb::1]:4444"); code != http.StatusUnauthorized {
		t.Fatalf("first attempt should reach the handler, got %d", code)
	}
	if code := post("[2001:db8:aa:bb::ffff:1.2.3.4]:4444"); code != http.StatusTooManyRequests {
		t.Fatalf("another address in the same /64 must share the bucket, got %d", code)
	}
	if code := post("[2001:db8:aa:bc::1]:4444"); code != http.StatusUnauthorized {
		t.Fatalf("the next /64 is another client, got %d", code)
	}
}
