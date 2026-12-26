package dialect

import (
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The 000121 migration must apply on the real pre-migration schema (000120):
// it backfills budget_snapshots.org_id and recomputes spent on the billable
// basis from usage_logs. Each period shape gets its own assertion, seeded
// through the models against the migrated tables.
func TestBudgetSnapshotsBillableBackfillMigration(t *testing.T) {
	c := pgChainAt(t, 120)
	db := c.db

	orgID, teamID, keyID := int64(10), int64(20), int64(30)
	require.NoError(t, db.Create(&model.Organization{ID: orgID, Name: "org", Status: 1}).Error)
	// A team has a creator: teams.created_by_id is NOT NULL and references users.
	ownerID := int64(5)
	require.NoError(t, db.Exec(`INSERT INTO users (id, username, password_hash, display_name, role_id)
		VALUES (?, 'budget-owner', 'x', 'Budget owner', (SELECT id FROM roles WHERE name = 'admin'))`, ownerID).Error)
	// Columns 000128 adds to teams and api_keys and 000129 adds to api_keys:
	// the models carry them, the table this migration runs on does not.
	require.NoError(t, db.Omit("cost_center_id").Create(&model.Team{ID: teamID, OrgID: &orgID, Name: "team", Status: 1, CreatedByID: ownerID}).Error)
	require.NoError(t, db.Omit("project_id", "application_id", "concurrency_limit").Create(&model.APIKey{ID: keyID, OrgID: &orgID, TeamID: &teamID, Name: "k", KeyPrefix: "cl-", KeyHash: "h", Status: 1, PriceMultiplier: 2.0}).Error)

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
	usage := func(requestID string, at time.Time, cost, billable float64) model.UsageLog {
		return model.UsageLog{RequestID: requestID, APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID,
			RouteType: "chat", ModelRequested: "m", ModelUsed: "m", StatusCode: 200,
			Cost: cost, BillableCost: billable, CreatedAt: at}
	}
	logs := []model.UsageLog{
		usage("bf-1", time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC), 10, 20),
		usage("bf-2", time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC), 10, 0),
		usage("bf-w1a", time.Date(2025, 12, 29, 12, 0, 0, 0, time.UTC), 5, 15),
		usage("bf-w1b", time.Date(2026, 1, 4, 23, 0, 0, 0, time.UTC), 5, 2.5),
		usage("bf-w2", time.Date(2026, 1, 5, 0, 30, 0, 0, time.UTC), 100, 200),
	}
	// Columns the chain adds to usage_logs after 000120 (000123, 000125, 000128,
	// 000132, 000135, 000137, 000138, 000141, 000144, 000151): the model carries
	// them, the table this migration runs on does not.
	laterColumns := []string{"provider_account_id", "plan_overflow", "affinity_hit", "plan_overflow_from_provider_id", "user_id", "project_id", "application_id", "cost_center_id", "engine_cache_created_tokens", "pricing_detail", "upstream_request_id", "prompt_hash", "loop_depth", "routing_rule_id", "routing_rule_name", "routing_zone", "classifier_id", "classifier_detail", "stream_end", "tokens_estimated"}
	for i := range logs {
		require.NoError(t, db.Omit(laterColumns...).Create(&logs[i]).Error)
	}

	c.steps(t, 1)

	assertSnapshot := func(targetType string, targetID int64, periodKey string, wantSpent float64) {
		t.Helper()
		var got model.BudgetSnapshot
		require.NoError(t, db.Where("target_type = ? AND target_id = ? AND period_key = ?", targetType, targetID, periodKey).First(&got).Error)
		require.NotNil(t, got.OrgID, "%s %s: org_id not backfilled", targetType, periodKey)
		assert.Equal(t, orgID, *got.OrgID)
		assert.InDelta(t, wantSpent, got.Spent, 1e-9)
	}

	// Key monthly 2026-01: bf-1 (20) + bf-2 (10 fallback) + bf-w1b (2.5) + bf-w2 (200) = 232.5.
	assertSnapshot("key", keyID, "2026-01", 232.5)
	// Team daily 2026-01-15: bf-1 (20) + bf-2 (10) = 30.
	assertSnapshot("team", teamID, "2026-01-15", 30)
	// Org cross-year ISO weekly 2026-W01: bf-w1a (15) + bf-w1b (2.5) = 17.5 (bf-w2 excluded);
	// org_id = target_id.
	assertSnapshot("org", orgID, "2026-W01", 17.5)
	// Purged period 2025-01 keeps its prior spent (77.5) while still getting org_id backfilled.
	assertSnapshot("team", teamID, "2025-01", 77.5)
}
