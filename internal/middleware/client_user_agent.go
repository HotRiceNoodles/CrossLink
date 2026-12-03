package middleware

import (
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
)

// ClientUserAgent records the inbound User-Agent on the request context, for
// upstream header policies in passthrough mode (docs/design/
// coding-token-plan-pool.md §5): a plan vendor that only serves a known coding
// client then sees the client's own User-Agent instead of the gateway's.
// Sanitized and bounded by the provider layer; an absent header adds nothing.
func ClientUserAgent() gin.HandlerFunc {
	return func(c *gin.Context) {
		if ua := c.GetHeader("User-Agent"); ua != "" {
			c.Request = c.Request.WithContext(provider.ContextWithClientUserAgent(c.Request.Context(), ua))
		}
		c.Next()
	}
}
