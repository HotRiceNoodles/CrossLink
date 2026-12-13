package dialect

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The 000127 migration must apply on the real pre-migration schema (000125):
// it adds priority and weight to capability_members, backfills each member's
// tier from its quality score the way a score-only write resolves to one, and
// turns cross-tier failover on for the capabilities that already exist.
func TestCapabilityMemberRoutingMigration(t *testing.T) {
	c := pgChainAt(t, 125)
	db := c.db

	// Capabilities and members as the old console left them: no tiers, no
	// weights — a member is a model name and a quality score.
	require.NoError(t, db.Exec(`INSERT INTO capabilities (id, org_id, name, modality, status) VALUES (7, 0, 'legacy-text', 'text', 1), (8, 3, 'org-text', 'text', 0)`).Error)
	seeded := []struct {
		capability int64
		name       string
		quality    int
		status     int
	}{
		{7, "q-100", 100, 1},
		{7, "q-95", 95, 1},
		{7, "q-90", 90, 1},
		{7, "q-85", 85, 1},
		{7, "q-80", 80, 1},
		{7, "q-0", 0, 1},
		// Out of range in the stored rows: clamped before the division.
		{7, "q-105", 105, 1},
		{7, "q-negative", -5, 0},
		{8, "org-member", 70, 1},
	}
	for _, m := range seeded {
		require.NoError(t, db.Exec(`INSERT INTO capability_members (capability_id, model_name, quality_score, status) VALUES (?, ?, ?, ?)`,
			m.capability, m.name, m.quality, m.status).Error)
	}

	type member struct {
		ModelName    string
		QualityScore int
		Priority     int
		Weight       int
	}
	// The tier is (100 − clamped score) / 10 in whole numbers: 100 and 95
	// both land in tier 0, 90 and 85 in tier 1. The score itself is left as
	// it was.
	routed := []member{
		{"q-100", 100, 0, 100},
		{"q-95", 95, 0, 100},
		{"q-90", 90, 1, 100},
		{"q-85", 85, 1, 100},
		{"q-80", 80, 2, 100},
		{"q-0", 0, 10, 100},
		{"q-105", 105, 0, 100},
		{"q-negative", -5, 10, 100},
		{"org-member", 70, 3, 100},
	}
	loadMembers := func() []member {
		t.Helper()
		var got []member
		require.NoError(t, db.Raw(`SELECT model_name, quality_score, priority, weight FROM capability_members ORDER BY capability_id, id`).Scan(&got).Error)
		return got
	}

	// 126 belongs to the commercial chain; `to` crosses it where it exists.
	c.to(t, 127)

	assert.Equal(t, routed, loadMembers())

	var failovers []int16
	require.NoError(t, db.Raw(`SELECT cross_tier_failover FROM capabilities ORDER BY id`).Scan(&failovers).Error)
	assert.Equal(t, []int16{1, 1}, failovers)

	var indexed int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE tablename = 'capability_members' AND indexname = 'idx_capability_members_priority'`).Scan(&indexed).Error)
	assert.Equal(t, int64(1), indexed)

	// Down takes the routing fields away and nothing else; up again rebuilds
	// the same tiers from the untouched scores.
	c.to(t, 125)

	var leftover []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns
		WHERE table_name IN ('capability_members', 'capabilities')
		  AND column_name IN ('priority', 'weight', 'cross_tier_failover')`).Scan(&leftover).Error)
	assert.Empty(t, leftover)
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_capability_members_priority'`).Scan(&indexed).Error)
	assert.Zero(t, indexed)
	var scores []int
	require.NoError(t, db.Raw(`SELECT quality_score FROM capability_members WHERE capability_id = 7 ORDER BY id`).Scan(&scores).Error)
	assert.Equal(t, []int{100, 95, 90, 85, 80, 0, 105, -5}, scores)

	c.to(t, 127)

	assert.Equal(t, routed, loadMembers())
}
