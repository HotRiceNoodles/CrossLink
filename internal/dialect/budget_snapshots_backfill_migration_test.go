package dialect

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const migBudgetBackfillUp = migDir + "000121_budget_snapshots_billable_backfill.up.sql"

func TestBudgetSnapshotsBillableBackfillMigration_SQLite(t *testing.T) {
	t.Parallel()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Organization{}, &model.Team{}, &model.APIKey{}, &model.UsageLog{}, &model.BudgetSnapshot{}))

	orgID := int64(10)
	teamID := int64(20)
	keyID := int64(30)
	require.NoError(t, db.Create(&model.Organization{ID: orgID, Name: "org", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Team{ID: teamID, OrgID: &orgID, Name: "team", Status: 1}).Error)
	require.NoError(t, db.Create(&model.APIKey{ID: keyID, OrgID: &orgID, TeamID: &teamID, Name: "k", KeyPrefix: "cl-", KeyHash: "h", Status: 1, PriceMultiplier: 2.0}).Error)

	// Historical snapshots with pre-migration cost-basis spent and NULL org_id.
	snaps := []model.BudgetSnapshot{
		{TargetType: "key", TargetID: keyID, PeriodKey: "2026-01", Spent: 20, Budget: 100},
		{TargetType: "team", TargetID: teamID, PeriodKey: "2026-01-15", Spent: 10, Budget: 100},
		// Cross-year ISO week 2026-W01 spans 2025-12-29 (Mon) .. 2026-01-04 (Sun).
		{TargetType: "org", TargetID: orgID, PeriodKey: "2026-W01", Spent: 10, Budget: 500},
		// Purged history: no usage_logs exist for 2025-01; existing spent must NOT be zeroed out.
		{TargetType: "team", TargetID: teamID, PeriodKey: "2025-01", Spent: 77.5, Budget: 100},
	}
	for i := range snaps {
		require.NoError(t, db.Create(&snaps[i]).Error)
	}

	// Usage logs in UTC:
	// - 2026-01-15: markup row (cost=10, billable=20) + legacy row (cost=10, billable=0 -> fallback 10)
	// - 2025-12-29 (Mon, ISO 2026-W01): cost=5, billable=15
	// - 2026-01-04 (Sun, ISO 2026-W01): cost=5, billable=2.5 (discount)
	// - 2026-01-05 (Mon, ISO 2026-W02): cost=100, billable=200 (must NOT bleed into 2026-W01)
	logs := []model.UsageLog{
		{RequestID: "bf-1", APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID, Cost: 10, BillableCost: 20, StatusCode: 200, CreatedAt: time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC)},
		{RequestID: "bf-2", APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID, Cost: 10, BillableCost: 0, StatusCode: 200, CreatedAt: time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)},
		{RequestID: "bf-w1a", APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID, Cost: 5, BillableCost: 15, StatusCode: 200, CreatedAt: time.Date(2025, 12, 29, 12, 0, 0, 0, time.UTC)},
		{RequestID: "bf-w1b", APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID, Cost: 5, BillableCost: 2.5, StatusCode: 200, CreatedAt: time.Date(2026, 1, 4, 23, 0, 0, 0, time.UTC)},
		{RequestID: "bf-w2", APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID, Cost: 100, BillableCost: 200, StatusCode: 200, CreatedAt: time.Date(2026, 1, 5, 0, 30, 0, 0, time.UTC)},
	}
	for i := range logs {
		require.NoError(t, db.Create(&logs[i]).Error)
	}

	applyMigrations(t, db, migFile(t, migBudgetBackfillUp), migBudgetBackfillUp)

	var got model.BudgetSnapshot
	// Key monthly 2026-01: bf-1 (20) + bf-2 (10 fallback) + bf-w1b (2.5) + bf-w2 (200) = 232.5; org_id backfilled.
	require.NoError(t, db.Where("target_type = 'key' AND target_id = ? AND period_key = '2026-01'", keyID).First(&got).Error)
	require.NotNil(t, got.OrgID)
	assert.Equal(t, orgID, *got.OrgID)
	assert.InDelta(t, 232.5, got.Spent, 1e-9)

	// Team daily 2026-01-15: bf-1 (20) + bf-2 (10) = 30; org_id backfilled.
	got = model.BudgetSnapshot{}
	require.NoError(t, db.Where("target_type = 'team' AND target_id = ? AND period_key = '2026-01-15'", teamID).First(&got).Error)
	require.NotNil(t, got.OrgID)
	assert.Equal(t, orgID, *got.OrgID)
	assert.InDelta(t, 30.0, got.Spent, 1e-9)

	// Org cross-year ISO weekly 2026-W01: bf-w1a (15) + bf-w1b (2.5) = 17.5 (bf-w2 excluded); org_id = target_id.
	got = model.BudgetSnapshot{}
	require.NoError(t, db.Where("target_type = 'org' AND target_id = ? AND period_key = '2026-W01'", orgID).First(&got).Error)
	require.NotNil(t, got.OrgID)
	assert.Equal(t, orgID, *got.OrgID)
	assert.InDelta(t, 17.5, got.Spent, 1e-9)

	// Purged period 2025-01 keeps its prior spent (77.5) while still getting org_id backfilled.
	got = model.BudgetSnapshot{}
	require.NoError(t, db.Where("target_type = 'team' AND target_id = ? AND period_key = '2025-01'", teamID).First(&got).Error)
	require.NotNil(t, got.OrgID)
	assert.Equal(t, orgID, *got.OrgID)
	assert.InDelta(t, 77.5, got.Spent, 1e-9)
}

func TestBudgetSnapshotsBillableBackfillMigration_AllDialectsPresent(t *testing.T) {
	t.Parallel()
	for _, dialect := range []string{"sqlite", "postgres", "mysql"} {
		for _, dir := range []string{"up", "down"} {
			p := filepath.Join("..", "..", "migrations", dialect, "000121_budget_snapshots_billable_backfill."+dir+".sql")
			b, err := os.ReadFile(p)
			require.NoError(t, err, "missing %s", p)
			assert.NotEmpty(t, b, "empty %s", p)
		}
	}
}
