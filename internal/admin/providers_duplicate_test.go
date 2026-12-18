package admin

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
)

// A provider name that is taken is a 409 with the code the console already knows — the
// one the onboarding wizard answers — not a 500. The unique index is the check, so a name
// held by a soft-deleted row or taken between two clicks is caught the same way.
func TestProviderCreate_DuplicateNameIsAConflict(t *testing.T) {
	for name, stored := range map[string]error{
		"PostgreSQL": errors.New(`ERROR: duplicate key value violates unique constraint "idx_providers_name" (SQLSTATE 23505)`),
		"SQLite":     errors.New(`UNIQUE constraint failed: providers.name`),
		"translated": gorm.ErrDuplicatedKey,
	} {
		t.Run(name, func(t *testing.T) {
			repo, modelRepo := defaultProviderMocks()
			repo.createFn = func(_ context.Context, _ *model.Provider) error { return stored }
			h := NewProviderHandler(repo, modelRepo, noOpCache{}, provider.NewRegistry(), nil, nil, nil, nil, nil, nil)

			c, w := newTestContext(t, http.MethodPost, "/admin/api/providers", gin.H{
				"name": "dup", "display_name": "Dup", "adapter_type": "openai_compatible",
				"base_url": "https://api.openai.com/v1", "api_key": "sk-x",
			})
			setAdminContext(c, 1, 1, "admin")
			h.Create(c)
			assert.Equal(t, http.StatusConflict, w.Code, "body: %s", w.Body.String())
			assert.Contains(t, w.Body.String(), `"error_code":"`+ErrProviderExists+`"`)
			assert.Contains(t, w.Body.String(), "provider name already exists")
		})
	}

	// Any other failure of the insert is still the server's.
	repo, modelRepo := defaultProviderMocks()
	repo.createFn = func(_ context.Context, _ *model.Provider) error { return errors.New("connection refused") }
	h := NewProviderHandler(repo, modelRepo, noOpCache{}, provider.NewRegistry(), nil, nil, nil, nil, nil, nil)
	c, w := newTestContext(t, http.MethodPost, "/admin/api/providers", gin.H{
		"name": "dup", "display_name": "Dup", "adapter_type": "openai_compatible",
		"base_url": "https://api.openai.com/v1", "api_key": "sk-x",
	})
	setAdminContext(c, 1, 1, "admin")
	h.Create(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code, "body: %s", w.Body.String())
	assert.NotContains(t, w.Body.String(), ErrProviderExists)
}
