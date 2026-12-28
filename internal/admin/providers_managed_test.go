package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// A channel a compute source registered is kept in step with the platform by the source's sync
// (docs/design/compute-pool-adapter.md §3.4): the admin API neither edits nor deletes it. A
// channel typed in by hand — one carrying no source, or a mark that names none — is edited as
// before.
func TestProviderHandler_ManagedChannelIsRefused(t *testing.T) {
	for name, extra := range map[string]string{
		"registered by a source": `{"compute_source_id": 3, "compute_endpoint": "qwen.inference"}`,
		"mark as text":           `{"compute_source_id": "3"}`,
	} {
		t.Run(name, func(t *testing.T) {
			stored := &model.Provider{ID: 7, Name: "cp-prod-qwen", DisplayName: "qwen", AdapterType: "openai_compatible",
				BaseURL: "http://qwen.inference.svc:8000/v1", Status: 1, ComputeZone: model.ComputeZoneInternalOwned,
				ExtraConfig: datatypes.JSON(extra)}
			updated, deleted := false, false
			repo, modelRepo := defaultProviderMocks()
			// A discovered channel comes with the mappings of its catalog: they must not
			// be the reason given — deleting them would not make the deletion go through.
			modelRepo.countByProviderIDFn = func(_ context.Context, _ int64) (int64, error) { return 2, nil }
			repo.getByIDFn = func(_ context.Context, _, id int64) (*model.Provider, error) {
				cp := *stored
				return &cp, nil
			}
			repo.updateFn = func(_ context.Context, _ *model.Provider) error { updated = true; return nil }
			repo.deleteFn = func(_ context.Context, _ int64) error { deleted = true; return nil }
			h := newProviderHandler(repo, modelRepo)

			c, w := newTestContext(t, http.MethodPut, "/api/v1/providers/7", map[string]any{"display_name": "Renamed"})
			setAdminContext(c, 1, 1, "admin")
			setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
			h.Update(c)
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"error_code":"`+ErrProviderManaged+`"`)
			assert.Contains(t, w.Body.String(), "compute source 3")
			assert.False(t, updated)

			c, w = newTestContext(t, http.MethodDelete, "/api/v1/providers/7", nil)
			setAdminContext(c, 1, 1, "admin")
			setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
			h.Delete(c)
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"error_code":"`+ErrProviderManaged+`"`)
			assert.NotContains(t, w.Body.String(), ErrProviderHasModels)
			assert.False(t, deleted)
		})
	}

	for name, extra := range map[string]string{"typed in by hand": `{}`, "mark naming no source": `{"compute_source_id": 0, "compute_endpoint": "x"}`, "junk": `not json`} {
		t.Run(name, func(t *testing.T) {
			stored := &model.Provider{ID: 7, Name: "hand", DisplayName: "h", AdapterType: "openai_compatible",
				BaseURL: "http://qwen.inference.svc:8000/v1", Status: 1, ExtraConfig: datatypes.JSON(extra)}
			updated := false
			repo, modelRepo := defaultProviderMocks()
			repo.getByIDFn = func(_ context.Context, _, id int64) (*model.Provider, error) {
				cp := *stored
				return &cp, nil
			}
			repo.updateFn = func(_ context.Context, _ *model.Provider) error { updated = true; return nil }
			h := newProviderHandler(repo, modelRepo)

			c, w := newTestContext(t, http.MethodPut, "/api/v1/providers/7", map[string]any{"display_name": "Renamed"})
			setAdminContext(c, 1, 1, "admin")
			setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
			h.Update(c)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.True(t, updated)
		})
	}
}
