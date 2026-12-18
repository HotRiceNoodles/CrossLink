package repository

import (
	"context"
	"fmt"
	"testing"

	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ListHealthProbePairs feeds the 000141 health prober (design §5): enabled
// text mappings on enabled non-pool providers, exact model names only —
// wildcards, non-text modalities, plan pools and disabled rows never probe.
func TestProviderModelCRUDRepo_ListHealthProbePairs(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))
	repo := NewProviderModelCRUDRepo(db)

	mkProv := func(name string, status int16, extra string) int64 {
		p := model.Provider{Name: name, DisplayName: name, AdapterType: "openai_compatible", Status: 1, APIKey: "sk-" + name}
		if extra != "" {
			p.ExtraConfig = []byte(extra)
		}
		require.NoError(t, db.Create(&p).Error)
		if status != 1 {
			// status is a default:1 column — Create reads 0 as "unset", so a
			// disabled row is written directly (same trick as api_key_repo_test).
			require.NoError(t, db.Model(&model.Provider{}).Where("id = ?", p.ID).Update("status", status).Error)
		}
		return p.ID
	}
	mkModel := func(providerID int64, name, model_name, modality string, status int16) {
		m := model.ProviderModel{ProviderID: providerID, ModelName: name, ProviderModel: model_name, Modality: modality, RoutingStrategy: "weighted_random", Status: 1}
		if status != 1 {
			require.NoError(t, db.Create(&m).Error)
			require.NoError(t, db.Model(&model.ProviderModel{}).Where("id = ?", m.ID).Update("status", status).Error)
			return
		}
		require.NoError(t, db.Create(&m).Error)
	}

	plain := mkProv("plain", 1, "")
	pool := mkProv("pool", 1, `{"plan_mode":true}`)
	off := mkProv("off", 0, "")
	mkModel(plain, "gpt-4o", "gpt-4o-upstream", "", 1)      // eligible (modality default)
	mkModel(plain, "glm-5", "glm-5-upstream", "text", 1)    // eligible (explicit text)
	mkModel(plain, "glm-*", "prefix-wildcard", "", 1)       // wildcard pattern: never probes
	mkModel(plain, "vision", "vision-upstream", "image", 1) // non-text modality
	mkModel(plain, "dead", "dead-upstream", "", 0)          // disabled mapping
	mkModel(pool, "pool-model", "pool-upstream", "", 1)     // plan pool: provider's own key is not the traffic key
	mkModel(off, "off-model", "off-upstream", "", 1)        // disabled provider
	// A second public model on the same channel model: the upstream sees the
	// same request, so it is one probe, not two.
	mkModel(plain, "gpt-4o-alias", "gpt-4o-upstream", "", 1)

	pairs, err := repo.ListHealthProbePairs(context.Background(), 200, 0)
	require.NoError(t, err)
	require.Len(t, pairs, 2, "one pair per channel model, whatever the fan-in")
	assert.Equal(t, "plain", pairs[0].ProviderName)
	assert.ElementsMatch(t, []string{"gpt-4o-upstream", "glm-5-upstream"}, []string{pairs[0].Model, pairs[1].Model})
	for _, p := range pairs {
		assert.Equal(t, "sk-plain", p.APIKey, "the provider's own key rides along for the probe")
	}

	// Pagination: the second page past the end is empty (the prober wraps on
	// a short page), and a mid-list offset starts where it stopped.
	page, err := repo.ListHealthProbePairs(context.Background(), 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "glm-5-upstream", page[0].Model)
	empty, err := repo.ListHealthProbePairs(context.Background(), 200, 2)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

// The rotation cursor stays deterministic: ordering by mapping id means a
// larger set is covered over consecutive (limit, offset) windows.
func TestProviderModelCRUDRepo_ListHealthProbePairs_OrderStable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))
	repo := NewProviderModelCRUDRepo(db)
	p := model.Provider{Name: "big", DisplayName: "big", AdapterType: "openai_compatible", Status: 1, APIKey: "sk-big"}
	require.NoError(t, db.Create(&p).Error)
	for i := 0; i < 5; i++ {
		m := model.ProviderModel{ProviderID: p.ID, ModelName: fmt.Sprintf("m%02d", i), ProviderModel: "up-" + fmt.Sprintf("m%02d", i), RoutingStrategy: "weighted_random", Status: 1}
		require.NoError(t, db.Create(&m).Error)
	}

	seen := ""
	for offset := 0; ; offset += 2 {
		page, err := repo.ListHealthProbePairs(context.Background(), 2, offset)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		for _, pair := range page {
			seen += pair.Model + ","
		}
	}
	assert.Equal(t, "up-m00,up-m01,up-m02,up-m03,up-m04,", seen)
}
