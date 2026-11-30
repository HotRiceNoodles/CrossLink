package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func serveMetrics(authKey string, header, value string) (int, bool) {
	gin.SetMode(gin.TestMode)
	served := false
	r := gin.New()
	r.GET("/metrics", GatewayMetricsAuth(authKey), func(c *gin.Context) {
		served = true
		c.String(http.StatusOK, "metrics")
	})
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	if header != "" {
		req.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, served
}

// Audit #29: with no key configured, a request that sends no credential at all
// used to pass ("" compared equal to "") — metrics, and behind the same auth
// pprof, were readable on every default deployment. No key now means the
// endpoint refuses everyone, whatever they present.
func TestGatewayMetricsAuth_FailsClosedWithoutKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ header, value string }{
		{"", ""},
		{"Authorization", "Bearer "},
		{"Authorization", "Bearer anything"},
		{"x-api-key", ""},
		{"x-api-key", "anything"},
	} {
		code, served := serveMetrics("", tc.header, tc.value)
		if code != http.StatusServiceUnavailable || served {
			t.Errorf("no key configured, %s=%q: status %d served=%v, want 503 and never served", tc.header, tc.value, code, served)
		}
	}
}

func TestGatewayMetricsAuth_ConfiguredKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		header, value string
		want          int
	}{
		{"bearer", "Authorization", "Bearer metrics-key", http.StatusOK},
		{"x-api-key", "x-api-key", "metrics-key", http.StatusOK},
		{"wrong key", "Authorization", "Bearer other", http.StatusUnauthorized},
		{"no credential", "", "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		code, served := serveMetrics("metrics-key", tc.header, tc.value)
		if code != tc.want || served != (tc.want == http.StatusOK) {
			t.Errorf("%s: status %d served=%v, want %d", tc.name, code, served, tc.want)
		}
	}
}
