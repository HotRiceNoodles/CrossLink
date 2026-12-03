package repository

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

// Wildcard passthrough (design §6.1) reads its rules through a dedicated
// query: only rows whose model_name carries a "*", only enabled ones, in the
// same read scope as FindByModelName (platform-global plus the org's own).
func TestProviderModelRepo_FindWildcardMappings(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))

	org7, org9 := int64(7), int64(9)
	providers := map[string]*model.Provider{}
	for _, s := range []struct {
		name string
		org  *int64
	}{{"global", nil}, {"own", &org7}, {"other", &org9}} {
		p := &model.Provider{Name: s.name, DisplayName: s.name, AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1, OrgID: s.org}
		require.NoError(t, db.Create(p).Error)
		providers[s.name] = p
	}
	seed := func(provider, modelName string, weight int, status int16) {
		m := &model.ProviderModel{
			ProviderID: providers[provider].ID, ModelName: modelName, ProviderModel: modelName,
			Weight: weight, Priority: 1, RoutingStrategy: "weighted_random",
		}
		require.NoError(t, db.Create(m).Error)
		// status defaults to 1 at the column: a disabled rule is written
		// through an explicit update.
		require.NoError(t, db.Model(m).Update("status", status).Error)
	}
	seed("global", "*", 100, 1)
	seed("global", "glm-*", 50, 1)
	seed("global", "gpt-4", 100, 1)    // an exact mapping is not a rule
	seed("global", "claude-*", 100, 0) // disabled
	seed("own", "qwen-*", 50, 1)
	seed("other", "kimi-*", 50, 1)

	repo := NewProviderModelRepo(db)
	ctx := context.Background()

	names := func(rows []model.ProviderModel) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.ModelName
		}
		return out
	}

	got, err := repo.FindWildcardMappings(ctx, 7)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, "*", got[0].ModelName, "weight order, as for exact lookups")
	assert.ElementsMatch(t, []string{"glm-*", "qwen-*"}, names(got)[1:])
	for _, r := range got {
		assert.NotEmpty(t, r.Provider.Name, "the provider is joined in, the resolver reads its extra_config")
		assert.Contains(t, []string{"global", "own"}, r.Provider.Name, "another org's rules stay private")
	}

	// A disabled rule is invisible ... and so is a soft-deleted one.
	require.NoError(t, db.Model(&model.ProviderModel{}).Where("model_name = ?", "qwen-*").Delete(&model.ProviderModel{}).Error)
	got, err = repo.FindWildcardMappings(ctx, 7)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"*", "glm-*"}, names(got))
}
