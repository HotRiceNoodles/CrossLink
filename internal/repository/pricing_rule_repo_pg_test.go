package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupPricingPGDB hands out a throwaway database built by the real
// migrations/postgres chain; it is dropped when the test ends.
func setupPricingPGDB(t *testing.T) *PricingRuleRepo {
	t.Helper()
	return NewPricingRuleRepo(dialecttest.PG(t).DB)
}

func seedPricingMapping(t *testing.T, repo *PricingRuleRepo) (providerID, mappingID int64) {
	t.Helper()
	db := repo.db
	p := &model.Provider{Name: "pricing-pg", DisplayName: "pricing", AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1}
	require.NoError(t, db.Create(p).Error)
	m := &model.ProviderModel{ProviderID: p.ID, ModelName: "client-alias", ProviderModel: "upstream-name", Weight: 1, Priority: 1, Status: 1, RoutingStrategy: "weighted_random", InputPrice: 3, OutputPrice: 15}
	require.NoError(t, db.Create(m).Error)
	return p.ID, m.ID
}

func TestPricingRuleRepo_Postgres(t *testing.T) {
	repo := setupPricingPGDB(t)
	db := repo.db
	ctx := context.Background()
	providerID, mappingID := seedPricingMapping(t, repo)

	half := 0.5
	from, to, max := "2026-12-01", "2026-12-31", int64(1_000_000)
	rules := []model.ModelPricingRule{
		{ProviderModelID: mappingID, Kind: model.PricingKindTimeWindow, Name: "夜间", DaysOfWeek: 127, StartMinute: 0, EndMinute: 480, Timezone: "Asia/Shanghai", EffectiveFrom: &from, EffectiveTo: &to, InputMultiplier: &half, OutputMultiplier: &half, Status: 1},
		{ProviderModelID: mappingID, Kind: model.PricingKindVolumeTier, Name: "量大", Period: model.PricingPeriodMonthly, Timezone: "Asia/Shanghai", MinTokens: 1_000_000, MaxTokens: &max, InputMultiplier: &half, Status: 1},
		{ProviderModelID: mappingID, Kind: model.PricingKindContextTier, Name: "停用", MinTokens: 0, MaxTokens: &max, InputPrice: &half, Status: 0},
	}
	for i := range rules {
		require.NoError(t, repo.Create(ctx, &rules[i]))
	}

	// The engine reads the enabled rules and the mapping's identity.
	enabled, err := repo.EnabledRules(ctx, mappingID)
	require.NoError(t, err)
	require.Len(t, enabled, 2)
	assert.Equal(t, model.PricingKindTimeWindow, enabled[0].Kind)
	assert.Equal(t, int16(127), enabled[0].DaysOfWeek)
	assert.Equal(t, from, *enabled[0].EffectiveFrom, "a DATE column reads back as YYYY-MM-DD")
	assert.Equal(t, to, *enabled[0].EffectiveTo)
	assert.Equal(t, half, *enabled[0].InputMultiplier)
	assert.Equal(t, max, *enabled[1].MaxTokens)
	pid, pm, err := repo.Mapping(ctx, mappingID)
	require.NoError(t, err)
	assert.Equal(t, providerID, pid)
	assert.Equal(t, "upstream-name", pm)
	found, err := repo.FindMapping(ctx, providerID, "upstream-name")
	require.NoError(t, err)
	assert.Equal(t, mappingID, found)

	all, err := repo.ListByMapping(ctx, mappingID)
	require.NoError(t, err)
	assert.Len(t, all, 3, "the admin list includes disabled rules")

	// Save rewrites every editable column, NULLs included.
	got, err := repo.Get(ctx, rules[0].ID)
	require.NoError(t, err)
	got.Name, got.EffectiveTo, got.EndMinute = "下半夜", nil, 300
	require.NoError(t, repo.Save(ctx, got))
	got, err = repo.Get(ctx, rules[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "下半夜", got.Name)
	assert.Equal(t, int16(300), got.EndMinute)
	assert.Nil(t, got.EffectiveTo, "cleared date stays NULL after Save")
	assert.Equal(t, from, *got.EffectiveFrom)

	// The volume ledger reads the tokens of the mapping's rows.
	pid8, pm8 := pid, pm
	require.NoError(t, db.Create(&model.UsageLog{RequestID: "r-1", RouteType: "openai", ModelRequested: "client-alias", ModelUsed: pm8, ProviderID: &pid8, InputTokens: 100, OutputTokens: 50, StatusCode: 200, Currency: "CNY", CreatedAt: time.Now().Add(-time.Hour)}).Error)
	require.NoError(t, db.Create(&model.UsageLog{RequestID: "r-2", RouteType: "openai", ModelRequested: "client-alias", ModelUsed: "other", ProviderID: &pid8, InputTokens: 999, OutputTokens: 999, StatusCode: 200, Currency: "CNY", CreatedAt: time.Now().Add(-time.Hour)}).Error)
	require.NoError(t, db.Create(&model.UsageLog{RequestID: "r-3", RouteType: "openai", ModelRequested: "client-alias", ModelUsed: pm8, ProviderID: &pid8, InputTokens: 7, OutputTokens: 7, StatusCode: 200, Currency: "CNY", CreatedAt: time.Now().Add(-48 * time.Hour)}).Error)
	sum, err := repo.SumMappingTokens(ctx, providerID, "upstream-name", time.Now().Add(-24*time.Hour))
	require.NoError(t, err)
	assert.EqualValues(t, 150, sum, "only this mapping's rows since the period start")

	// usage_logs carries the pricing record column (migration 000135).
	require.NoError(t, db.Create(&model.UsageLog{RequestID: "r-4", RouteType: "openai", ModelRequested: "client-alias", ModelUsed: pm8, ProviderID: &pid8, StatusCode: 200, Currency: "CNY", PricingDetail: []byte(`{"input_price":1.5,"hits":[]}`)}).Error)
	var raw string
	require.NoError(t, db.Raw("SELECT pricing_detail::text FROM usage_logs WHERE request_id = ?", "r-4").Scan(&raw).Error)
	assert.JSONEq(t, `{"input_price":1.5,"hits":[]}`, raw)

	n, err := repo.Delete(ctx, rules[2].ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	n, err = repo.Delete(ctx, rules[2].ID)
	require.NoError(t, err)
	assert.EqualValues(t, 0, n)

	// Hard-deleting a mapping takes its rules with it.
	require.NoError(t, db.Unscoped().Delete(&model.ProviderModel{}, mappingID).Error)
	left, err := repo.ListByMapping(ctx, mappingID)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestModelCatalogRepo_Postgres(t *testing.T) {
	db := dialecttest.PG(t).DB
	repo := NewModelCatalogRepo(db)
	ctx := context.Background()

	p := &model.Provider{Name: "catalog-pg", DisplayName: "catalog", AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1}
	require.NoError(t, db.Create(p).Error)
	// Two mappings of one model: (provider, model, upstream name) is the unique
	// key, so the two upstream names differ by index — not by a clock reading,
	// which is the same on Windows for two inserts inside one 0.5ms tick.
	for i, name := range []string{"m-b", "m-a", "m-a"} {
		require.NoError(t, db.Create(&model.ProviderModel{ProviderID: p.ID, ModelName: name, ProviderModel: fmt.Sprintf("up-%s-%d", name, i), Weight: 1, Priority: 1, Status: 1, RoutingStrategy: "weighted_random"}).Error)
	}
	live, err := repo.ListLiveModels(ctx, 0)
	require.NoError(t, err)
	require.Len(t, live, 2)
	assert.Equal(t, "m-a", live[0].ModelName)
	assert.Equal(t, 2, live[0].MappingCount)
	assert.Equal(t, 2, live[0].EnabledCount)

	// Upsert twice on the platform entry (org 0): the second call updates.
	deprecated := "2027-06-30"
	e := &model.ModelCatalogEntry{ModelName: "m-a", DisplayName: "A", Lifecycle: model.CatalogLifecycleDeprecated, DeprecatedAt: &deprecated, Tags: []byte(`["x"]`), UpdatedBy: 5}
	require.NoError(t, repo.Upsert(ctx, e))
	e.DisplayName, e.DeprecatedAt, e.Tags = "A2", nil, []byte(`[]`)
	e.Lifecycle = model.CatalogLifecycleGA
	require.NoError(t, repo.Upsert(ctx, e))
	own, platform, err := repo.Entries(ctx, 7)
	require.NoError(t, err)
	require.Contains(t, platform, "m-a")
	assert.Equal(t, "A2", platform["m-a"].DisplayName)
	assert.Nil(t, platform["m-a"].DeprecatedAt)
	assert.Equal(t, int64(5), platform["m-a"].UpdatedBy)
	assert.Empty(t, own)

	org7 := &model.ModelCatalogEntry{OrgID: 7, ModelName: "m-a", DisplayName: "组织版", Lifecycle: model.CatalogLifecycleBeta, Tags: []byte(`[]`)}
	require.NoError(t, repo.Upsert(ctx, org7))
	own, platform, err = repo.Entries(ctx, 7)
	require.NoError(t, err)
	assert.Equal(t, "组织版", own["m-a"].DisplayName)
	assert.Equal(t, "A2", platform["m-a"].DisplayName)

	n, err := repo.Delete(ctx, 7, "m-a")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	own, _, err = repo.Entries(ctx, 7)
	require.NoError(t, err)
	assert.Empty(t, own)
}
