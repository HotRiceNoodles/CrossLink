package middleware

import (
	"crypto/subtle"
	"net/http"

	"github.com/gin-gonic/gin"
)

// GatewayMetricsAuth protects the /metrics endpoint with the gateway auth key.
func GatewayMetricsAuth(authKey string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// No key configured → fail closed. With authKey == "" a request that
		// sends no credential at all compares "" against "" and passes
		// (ConstantTimeCompare returns 1), which exposed metrics — and, behind
		// the same auth, pprof — on every deployment leaving the key empty,
		// the default (audit #29).
		if authKey == "" {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error": "metrics endpoint disabled: no auth key configured",
			})
			return
		}
		key := c.GetHeader("Authorization")
		if token, ok := BearerCredentials(key); ok {
			key = token
		}
		if key == "" {
			key = c.GetHeader("x-api-key")
		}
		if subtle.ConstantTimeCompare([]byte(key), []byte(authKey)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Next()
	}
}
