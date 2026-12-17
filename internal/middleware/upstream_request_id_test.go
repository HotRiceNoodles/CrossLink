package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/gin-gonic/gin"
)

func TestUpstreamRequestIDTap_InstallsTap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	UpstreamRequestIDTap()(c)

	// The tap must be reachable both from the gin context and from the
	// request context the outbound transport actually reads.
	fromGin := UpstreamRequestID(c)
	if fromGin != "" {
		t.Fatalf("fresh tap ID = %q, want empty", fromGin)
	}
	tap := upstream.RequestIDTapFromContext(c.Request.Context())
	if tap == nil {
		t.Fatal("tap not installed into the request context")
	}

	h := http.Header{}
	h.Set("X-Request-Id", "req_wired")
	tap.Capture(h)
	if got := UpstreamRequestID(c); got != "req_wired" {
		t.Fatalf("UpstreamRequestID = %q, want %q", got, "req_wired")
	}
}

func TestUpstreamRequestIDTap_RequestContextRewritten(t *testing.T) {
	// The middleware replaces c.Request with one carrying the tap, so code
	// that dials out with c.Request.Context() (every upstream attempt)
	// captures into the same tap the billing path reads.
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	before := c.Request

	UpstreamRequestIDTap()(c)

	if c.Request == before {
		t.Fatal("c.Request was not replaced with the tap-carrying context")
	}
	if upstream.RequestIDTapFromContext(c.Request.Context()) == nil {
		t.Fatal("tap missing from the rewritten request context")
	}
	// The original request's context is untouched (WithContext copies).
	if upstream.RequestIDTapFromContext(before.Context()) != nil {
		t.Fatal("the pre-tap request context must not carry the tap")
	}
}

func TestUpstreamRequestID_NoTap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	if got := UpstreamRequestID(c); got != "" {
		t.Fatalf("UpstreamRequestID without tap = %q, want empty", got)
	}
	// A bare context (no gin request either) must not panic.
	bare, _ := gin.CreateTestContext(httptest.NewRecorder())
	if got := UpstreamRequestID(bare); got != "" {
		t.Fatalf("UpstreamRequestID without request = %q, want empty", got)
	}
}
