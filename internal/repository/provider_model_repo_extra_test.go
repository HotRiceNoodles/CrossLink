package repository

// Audit #25: the write paths must not share the read scope. Platform-global
// providers (org_id IS NULL) are readable by every tenant; writing their
// model mappings requires the platform scope.

import (
	"context"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/model"
)

// newProviderModelOwnershipDB seeds a platform-global provider (org_id NULL)
// and one owned by org 7, each with a mapping; it returns
// (repo, db, globalProviderID, globalModelID, ownProviderID, ownModelID).
func newProviderModelOwnershipDB(t *testing.T) (*ProviderModelCRUDRepo, *gorm.DB, int64, int64, int64, int64) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))

	org := int64(7)
	var globalProviderID, globalModelID, ownProviderID, ownModelID int64
	for _, s := range []struct {
		name string
		org  *int64
	}{{"global", nil}, {"own", &org}} {
		p := &model.Provider{Name: s.name, DisplayName: s.name, AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1, OrgID: s.org}
		require.NoError(t, db.Create(p).Error)
		m := &model.ProviderModel{ProviderID: p.ID, ModelName: "model-" + s.name, ProviderModel: "up-" + s.name, Weight: 1, Priority: 1, Status: 1, RoutingStrategy: "weighted_random"}
		require.NoError(t, db.Create(m).Error)
		if s.org == nil {
			globalProviderID, globalModelID = p.ID, m.ID
		} else {
			ownProviderID, ownModelID = p.ID, m.ID
		}
	}
	return NewProviderModelCRUDRepo(db), db, globalProviderID, globalModelID, ownProviderID, ownModelID
}

func TestProviderModelWrites_StrictOwnership(t *testing.T) {
	t.Parallel()
	repo, db, globalProvider, globalModel, ownProvider, ownModel := newProviderModelOwnershipDB(t)
	ctx := context.Background()

	weightOf := func(id int64) int {
		var m model.ProviderModel
		require.NoError(t, db.First(&m, id).Error)
		return m.Weight
	}

	// Reads stay lenient: the global mapping belongs to org 7's catalog too.
	_, err := repo.GetByID(ctx, globalModel, 7)
	require.NoError(t, err)

	// Writes from org 7 against the global mapping are refused and leave the row untouched.
	m, err := repo.GetByID(ctx, globalModel, 7)
	require.NoError(t, err)
	m.Weight = 99
	assert.Error(t, repo.Update(ctx, m, 7), "Update must refuse a platform-global mapping for a tenant")
	assert.Equal(t, 1, weightOf(globalModel))
	assert.Error(t, repo.Delete(ctx, globalModel, 7), "Delete must refuse a platform-global mapping for a tenant")
	assert.Equal(t, 1, weightOf(globalModel), "a refused delete must keep the row")
	assert.Error(t, repo.Create(ctx, &model.ProviderModel{ProviderID: globalProvider, ModelName: "added", ProviderModel: "up"}, 7),
		"Create must refuse a platform-global provider for a tenant")

	// The tenant's own provider is fully writable.
	own, err := repo.GetByID(ctx, ownModel, 7)
	require.NoError(t, err)
	own.Weight = 5
	require.NoError(t, repo.Update(ctx, own, 7))
	assert.Equal(t, 5, weightOf(ownModel))
	require.NoError(t, repo.Create(ctx, &model.ProviderModel{ProviderID: ownProvider, ModelName: "added", ProviderModel: "up"}, 7))
	require.NoError(t, repo.Delete(ctx, ownModel, 7))

	// The platform scope keeps full control of the global mapping.
	gm, err := repo.GetByID(ctx, globalModel, 0)
	require.NoError(t, err)
	gm.Weight = 7
	require.NoError(t, repo.Update(ctx, gm, 0))
	assert.Equal(t, 7, weightOf(globalModel))
}
