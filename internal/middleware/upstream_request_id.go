package middleware

import (
	"github.com/crosslink/internal/debug/upstream"
	"github.com/gin-gonic/gin"
)

const upstreamTapKey = "upstream_request_id_tap"

// UpstreamRequestIDTap installs the per-request upstream request-id tap: the
// outbound transport captures the request id every upstream response carries
// back (debug mode or not — see upstream.RequestIDTap), and usage rows read
// it via UpstreamRequestID at billing time. Mounted after auth and admission
// limits, so requests the gateway rejects early never pay for the tap.
func UpstreamRequestIDTap() gin.HandlerFunc {
	return func(c *gin.Context) {
		tap := upstream.NewRequestIDTap()
		c.Set(upstreamTapKey, tap)
		if c.Request != nil {
			c.Request = c.Request.WithContext(upstream.WithRequestIDTap(c.Request.Context(), tap))
		}
		c.Next()
	}
}

// UpstreamRequestID returns the upstream request id the transport captured
// for this request ("" = no tap, or no upstream response carried one).
func UpstreamRequestID(c *gin.Context) string {
	if v, ok := c.Get(upstreamTapKey); ok {
		if tap, ok := v.(*upstream.RequestIDTap); ok {
			return tap.ID()
		}
	}
	// Fallback for contexts where only the request context carries the tap.
	if c.Request != nil {
		return upstream.RequestIDTapFromContext(c.Request.Context()).ID()
	}
	return ""
}
