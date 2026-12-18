package admin

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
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

// The mappings of a discovered channel follow the endpoint's catalog: a model not mapped yet is
// mapped at the default weight, one mapped before keeps what its administrator set and is
// switched back on if it had been switched off, and one the endpoint no longer lists is
// switched off — not deleted. A mapping the administrator wrote under a public name of its own
// (an alias, so that a rule can pin "chat-main" to the pool) is not the endpoint's to switch off
// while it still lists its upstream model; one whose upstream model is gone too is.
func TestSyncDiscoveredModels(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))
	h := &ProviderHandler{
		modelCRUD: repository.NewProviderModelCRUDRepo(db),
		modelRepo: repository.NewProviderModelCRUDRepo(db),
		cache:     &noopCacheInvalidator{},
	}
	channel := &model.Provider{Name: "cp-prod-qwen", DisplayName: "qwen", AdapterType: "openai_compatible",
		BaseURL: "http://qwen.inference.svc:8000/v1", Status: 1, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	require.NoError(t, db.Create(channel).Error)
	now := time.Now()
	for _, row := range []model.ProviderModel{
		{ProviderID: channel.ID, ModelName: "off-before", ProviderModel: "off-before", Status: 0, Weight: 7, InputPrice: 3, CreatedAt: now, UpdatedAt: now},
		{ProviderID: channel.ID, ModelName: "kept", ProviderModel: "kept-alias", Status: 1, Weight: 55, MaxContext: ctxLimit(4096), CreatedAt: now, UpdatedAt: now},
		{ProviderID: channel.ID, ModelName: "gone", ProviderModel: "gone", Status: 1, Weight: 100, CreatedAt: now, UpdatedAt: now},
		{ProviderID: channel.ID, ModelName: "chat-main", ProviderModel: "new", Status: 1, Weight: 30, CreatedAt: now, UpdatedAt: now},
		{ProviderID: channel.ID, ModelName: "dev-*", ProviderModel: "*", Status: 1, CreatedAt: now, UpdatedAt: now},
		{ProviderID: channel.ID, ModelName: "stray", ProviderModel: "stray-model", Status: 1, CreatedAt: now, UpdatedAt: now},
	} {
		require.NoError(t, db.Create(&row).Error)
	}
	// GORM leaves a zero status to the column's default (1) on insert: switch it off explicitly.
	require.NoError(t, db.Model(&model.ProviderModel{}).Where("provider_id = ? AND model_name = ?", channel.ID, "off-before").Update("status", 0).Error)

	mapped, switchedOff, err := h.SyncDiscoveredModels(context.Background(), channel, []string{" kept ", "new", "new", ""})
	require.NoError(t, err)
	assert.Equal(t, 1, mapped, "new alone: kept was mapped and switched on already")
	assert.Equal(t, 2, switchedOff, "gone, and the alias whose upstream model the endpoint does not serve")

	mapping := func(name string) model.ProviderModel {
		var row model.ProviderModel
		require.NoError(t, db.Where("provider_id = ? AND model_name = ?", channel.ID, name).First(&row).Error)
		return row
	}
	fresh := mapping("new")
	assert.Equal(t, int16(1), fresh.Status)
	assert.Equal(t, 100, fresh.Weight, "a concrete model is meant to be routed to")
	assert.Equal(t, "new", fresh.ProviderModel)
	kept := mapping("kept")
	assert.Equal(t, int16(1), kept.Status)
	assert.Equal(t, "kept-alias", kept.ProviderModel, "the administrator's upstream name stays")
	assert.Equal(t, 55, kept.Weight, "the administrator's weight stays")
	require.NotNil(t, kept.MaxContext)
	assert.Equal(t, 4096, *kept.MaxContext)
	assert.Equal(t, int16(0), mapping("off-before").Status, "a model the endpoint does not list stays off")
	assert.Equal(t, float64(3), mapping("off-before").InputPrice)
	gone := mapping("gone")
	assert.Equal(t, int16(0), gone.Status, "switched off, still there to read the usage recorded against it")
	alias := mapping("chat-main")
	assert.Equal(t, int16(1), alias.Status, "the administrator's alias to a model the endpoint serves is left on")
	assert.Equal(t, 30, alias.Weight)
	assert.Equal(t, "new", alias.ProviderModel)
	assert.Equal(t, int16(1), mapping("dev-*").Status, "a passthrough is not a model of the catalog")
	assert.Equal(t, int16(0), mapping("stray").Status, "a mapping to a model the endpoint does not serve")

	// The endpoint lists the old model again: it is switched back on, nothing else moves —
	// a model already off and still unlisted is left as it is.
	mapped, switchedOff, err = h.SyncDiscoveredModels(context.Background(), channel, []string{"kept", "new", "off-before"})
	require.NoError(t, err)
	assert.Equal(t, 1, mapped)
	assert.Equal(t, 0, switchedOff)
	assert.Equal(t, int16(1), mapping("off-before").Status)
	assert.Equal(t, int16(0), mapping("gone").Status)

	mapped, switchedOff, err = h.SyncDiscoveredModels(context.Background(), channel, []string{"kept", "new", "off-before", "gone"})
	require.NoError(t, err)
	assert.Equal(t, 1, mapped, "gone comes back on")
	assert.Equal(t, 0, switchedOff)
	assert.Equal(t, int16(1), mapping("gone").Status)

	// The alias's upstream model leaves the catalog: the alias goes off with it. When the model
	// returns, the catalog's own mapping comes back on; the alias is the administrator's to switch on.
	mapped, switchedOff, err = h.SyncDiscoveredModels(context.Background(), channel, []string{"kept", "gone"})
	require.NoError(t, err)
	assert.Equal(t, 0, mapped)
	assert.Equal(t, 3, switchedOff, "new, chat-main → new, off-before")
	assert.Equal(t, int16(0), mapping("new").Status)
	assert.Equal(t, int16(0), mapping("chat-main").Status)

	mapped, switchedOff, err = h.SyncDiscoveredModels(context.Background(), channel, []string{"kept", "new", "gone"})
	require.NoError(t, err)
	assert.Equal(t, 1, mapped, "new comes back on")
	assert.Equal(t, 0, switchedOff)
	assert.Equal(t, int16(1), mapping("new").Status)
	assert.Equal(t, int16(0), mapping("chat-main").Status, "not re-opened by the sync: that is the administrator's call")
}

func ctxLimit(v int) *int { return &v }
