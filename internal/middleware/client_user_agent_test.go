package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClientUserAgent verifies the middleware records the inbound User-Agent
// on the REQUEST context (not gin's key space): the handlers derive their own
// request contexts from it, and the upstream transport reads it from the
// outgoing request — a value kept only on the gin.Context would not survive
// either hop.
func TestClientUserAgent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var ua string
	r := gin.New()
	r.Use(ClientUserAgent())
	r.Use(func(c *gin.Context) {
		// A handler-style re-derivation (what withAffinityKey and the overflow
		// gate do) must keep the value.
		c.Request = c.Request.WithContext(c.Request.Context())
		ua = provider.ClientUserAgentFrom(c.Request.Context())
		c.Status(http.StatusNoContent)
	})

	do := func(userAgent string) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code)
	}

	do("Cursor/0.45 (Windows; amd64)")
	assert.Equal(t, "Cursor/0.45 (Windows; amd64)", ua)

	// Control characters never reach an upstream header value.
	do("claude-cli/2.1\r\nX-Injected: 1")
	assert.Equal(t, "claude-cli/2.1X-Injected: 1", ua)

	do("")
	assert.Equal(t, "", ua, "an absent header adds nothing to the context")
}
