package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// The scheme of an Authorization header is case-insensitive (RFC 9110 §11.4):
// an admin client sending "bearer …" was read as carrying a token of that
// whole text, and answered 401.
func TestAdminToken_BearerSchemeIsCaseInsensitive(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	for auth, want := range map[string]string{
		"Bearer jwt-x": "jwt-x", "bearer jwt-x": "jwt-x", "BEARER jwt-x": "jwt-x", "": "",
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/me", nil)
		if auth != "" {
			c.Request.Header.Set("Authorization", auth)
		}
		assert.Equal(t, want, adminToken(c), "Authorization: %q", auth)
	}
}
