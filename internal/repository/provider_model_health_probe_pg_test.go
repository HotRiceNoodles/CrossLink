package repository

import (
	"context"
	"testing"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// ListHealthProbePairs feeds the 000141 health prober (design §5): enabled
// text mappings on enabled non-pool providers, exact model names only —
// wildcards, non-text modalities, plan pools and disabled rows never probe.
//
// The same listing on real PostgreSQL, where providers.extra_config is JSONB.
// The SQLite-only test above cannot see this dialect: the acceptance walk
// switched the probe on and nothing was ever probed, because the pair listing
// failed on every pass (COALESCE with ” is a cast error on a jsonb column).
func TestProviderModelCRUDRepo_ListHealthProbePairs_Postgres(t *testing.T) {
	p := dialecttest.PG(t)
	repo := NewProviderModelCRUDRepo(p.DB)

	mkProv := func(name string, extra *datatypes.JSON) int64 {
		prov := model.Provider{Name: name, DisplayName: name, AdapterType: "openai_compatible",
			BaseURL: "http://upstream.invalid/v1", APIKey: "sk-" + name, Status: 1}
		if extra != nil {
			prov.ExtraConfig = *extra
		}
		require.NoError(t, p.DB.Create(&prov).Error)
		return prov.ID
	}
	mkModel := func(providerID int64, name, upstream string) {
		m := model.ProviderModel{ProviderID: providerID, ModelName: name, ProviderModel: upstream,
			Weight: 100, Priority: 1, RoutingStrategy: "weighted_random", Status: 1}
		require.NoError(t, p.DB.Create(&m).Error)
	}
	// Written the way every write path writes it; jsonb stores it with a space
	// after the colon, which a LIKE written for SQLite's stored text misses.
	pool := datatypes.JSON(`{"plan_mode":true}`)
	plain := mkProv("plain", nil)
	// Other configuration in the same column: not a pool, still probes.
	other := datatypes.JSON(`{"notes":"channel owned by platform team"}`)
	otherID := mkProv("other-config", &other)
	poolID := mkProv("pool", &pool)
	mkModel(plain, "gpt-4o", "gpt-4o-upstream")
	mkModel(plain, "glm-*", "prefix-wildcard")
	// A second public model on the same channel model: one probe on PostgreSQL too.
	mkModel(plain, "gpt-4o-alias", "gpt-4o-upstream")
	mkModel(otherID, "glm-5", "glm-5-upstream")
	mkModel(poolID, "pool-model", "pool-upstream")

	pairs, err := repo.ListHealthProbePairs(context.Background(), 200, 0)
	require.NoError(t, err, "the listing must run on PostgreSQL at all")
	require.Len(t, pairs, 2, "plain + other-config providers only, one pair per channel model: wildcards, fan-in and plan pools never add probes")
	assert.Equal(t, "plain", pairs[0].ProviderName)
	assert.Equal(t, "gpt-4o-upstream", pairs[0].Model)
	assert.Equal(t, "sk-plain", pairs[0].APIKey)
	assert.Empty(t, pairs[0].ExtraConfig, "a NULL extra_config rides along empty")
	assert.Equal(t, "glm-5-upstream", pairs[1].Model)
	assert.JSONEq(t, `{"notes":"channel owned by platform team"}`, string(pairs[1].ExtraConfig), "the raw config rides along for the prober's own re-check")
}
