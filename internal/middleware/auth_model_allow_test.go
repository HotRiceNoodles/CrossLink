package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"gorm.io/datatypes"
)

// The key's model allow-list on a route that learns its model from the
// parsed form rather than off the JSON body — the same reading RequireModel
// gives, patterns included, and the same answer to the client.
func TestModelAllowedFor(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)

	assert.True(t, ModelAllowedFor(c, "dall-e-3"), "no key in the context: nothing to enforce")

	c.Set("api_key", &model.APIKey{ID: 7, AllowedModels: datatypes.JSON(`["gpt-4o-mini","tts-*"]`)})
	assert.True(t, ModelAllowedFor(c, "gpt-4o-mini"), "an exact entry")
	assert.True(t, ModelAllowedFor(c, "tts-1-hd"), "a pattern entry")
	assert.False(t, ModelAllowedFor(c, "dall-e-3"), "a model that is neither")

	c.Set("api_key", &model.APIKey{ID: 8, AllowedModels: datatypes.JSON(`[]`)})
	assert.True(t, ModelAllowedFor(c, "dall-e-3"), "an empty list allows every model, as it does on the JSON routes")
	c.Set("api_key", &model.APIKey{ID: 9, AllowedModels: datatypes.JSON(`not a list`)})
	assert.True(t, ModelAllowedFor(c, "dall-e-3"), "an unreadable list fails open, as it does on the JSON routes")

	c.Set("api_key", &model.APIKey{ID: 7, AllowedModels: datatypes.JSON(`["gpt-4o-mini"]`)})
	RefuseModel(c)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "model not allowed for this key")
	assert.Contains(t, w.Body.String(), "permission_error")
}
