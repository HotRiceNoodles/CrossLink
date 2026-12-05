package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The cross-model fallback chain lives in extra_config and was never validated
// on write: a mis-shaped value was stored and then silently skipped at dispatch.
func TestModelFallbackChain_ValidatedOnWrite(t *testing.T) {
	t.Parallel()
	h, _, providerID, existingID := newModelGapEnv(t)

	create := func(name string, extra gin.H) *httptest.ResponseRecorder {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/models", gin.H{
			"provider_id": providerID, "model_name": name, "provider_model": "u",
			"weight": 1, "priority": 1, "routing_strategy": "weighted_random",
			"extra_config": extra,
		})
		h.Create(c)
		return w
	}

	w := create("fb-ok", gin.H{"fallback_models": []string{"g-model", "other"}})
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	for name, extra := range map[string]gin.H{
		"self reference":    {"fallback_models": []string{"self-name"}},
		"not a list":        {"fallback_models": "g-model"},
		"duplicate entries": {"fallback_models": []string{"g-model", "g-model"}},
		"blank entry":       {"fallback_models": []string{"g-model", ""}},
	} {
		w := create("self-name", extra)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
		assert.Contains(t, w.Body.String(), ErrModelExtensionInvalid, name)
	}

	// Update runs the same gate against the stored mapping's name.
	c, w2 := newTestContext(t, http.MethodPut, "/admin/api/models/1", gin.H{
		"extra_config": gin.H{"fallback_models": []string{"g-model"}},
	})
	c.Params = gin.Params{{Key: "id", Value: idOf(existingID)}}
	h.Update(c)
	assert.Equal(t, http.StatusBadRequest, w2.Code, w2.Body.String())
	assert.Contains(t, w2.Body.String(), "own model_name")
}
