package repository

import (
	"context"
	"testing"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The capability admin leans on two reads the list pages did not need before:
// a model's mappings whatever their status (to tell "no mapping" from "mapping
// switched off") and one resource's own audit trail.

func TestProviderModelRepo_FindByModelNameAnyStatus(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))
	p := &model.Provider{Name: "p", DisplayName: "p", AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1}
	require.NoError(t, db.Create(p).Error)
	for _, s := range []struct {
		upstream string
		status   int16
	}{{"live", 1}, {"off", 0}} {
		m := &model.ProviderModel{ProviderID: p.ID, ModelName: "m", ProviderModel: s.upstream, Weight: 10, Priority: 1, RoutingStrategy: "weighted_random"}
		require.NoError(t, db.Create(m).Error)
		// status defaults to 1 at the column: a disabled mapping is written
		// through an explicit update.
		require.NoError(t, db.Model(m).Update("status", s.status).Error)
	}
	repo := NewProviderModelRepo(db)
	ctx := context.Background()

	active, err := repo.FindByModelName(ctx, "m", 0)
	require.NoError(t, err)
	require.Len(t, active, 1, "routing only ever sees the live mapping")
	assert.Equal(t, "live", active[0].ProviderModel)

	all, err := repo.FindByModelNameAnyStatus(ctx, "m", 0)
	require.NoError(t, err)
	require.Len(t, all, 2)
	upstreams := []string{all[0].ProviderModel, all[1].ProviderModel}
	assert.ElementsMatch(t, []string{"live", "off"}, upstreams)
	assert.NotEmpty(t, all[0].Provider.Name, "the provider is joined in, as for exact lookups")

	none, err := repo.FindByModelNameAnyStatus(ctx, "no-such-model", 0)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestAuditLogRepo_ResourceIDFilter(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.AuditLog{}))
	repo := NewAuditLogRepo(db, dialecttest.SQLite())
	ctx := context.Background()
	row := func(action, resourceType, resourceID string) *model.AuditLog {
		return &model.AuditLog{Username: "u", Action: action, ResourceType: resourceType, ResourceID: resourceID, Status: "success"}
	}
	require.NoError(t, repo.CreateBatch(ctx, []*model.AuditLog{
		row("capability:create", "capability", "1"),
		row("capability:create", "capability_member", "1"), // a member change, filed under its capability
		row("capability:create", "capability", "12"),       // a neighbouring id must not match by prefix
		row("capability:create", "capability", "2"),
	}))

	logs, total, err := repo.List(ctx, AuditFilter{ResourceID: "1"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, total, "exact match, across resource types")
	assert.Len(t, logs, 2)

	logs, total, err = repo.List(ctx, AuditFilter{ResourceID: "1", ResourceType: "capability"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total, "narrowed by resource type")
	assert.Equal(t, "capability", logs[0].ResourceType)

	_, total, err = repo.List(ctx, AuditFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 4, total, "no filter: unchanged")
}
