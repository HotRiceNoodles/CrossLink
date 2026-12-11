package dialect

import (
	"os"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/require"
)

// Real migration-chain regressions for the guardrail_truncated column
// (round-12), each on a scratch PostgreSQL database with the chain replayed by
// golang-migrate — the executor a deployment uses:
//
//   - the chain before 000079 must not contain the column (the round-11
//     duplicate-column fault class: it may exist in exactly one place, the
//     migration), and 000079 adds it;
//   - deployed upgrade: a database left before 000079 cannot write the column;
//     applying 000079 fixes it;
//   - rollback and re-upgrade: the down migration removes the column, up
//     restores it;
//   - model parity: the gorm model round-trips the flag once the column is
//     present (AutoMigrate minus the column simulates the deployed table).

const truncatedColumn = "guardrail_truncated"

func TestFreshInstallMigrationChainAppliesCleanly(t *testing.T) {
	c := pgChainAt(t, 78)

	if c.db.Migrator().HasColumn("usage_logs", truncatedColumn) {
		t.Fatal("the chain before 000079 already contains guardrail_truncated — fresh installs would fail on a duplicate column")
	}
	c.steps(t, 1)
	if !c.db.Migrator().HasColumn("usage_logs", truncatedColumn) {
		t.Fatal("000079 did not add guardrail_truncated")
	}
}

// A database deployed before 000079 cannot write the new column; applying
// 000079 upgrades it. Column semantics verified with an explicit column-list
// INSERT/SELECT (model-level parity is covered separately below).
func TestDeployedUpgradeMigrationAddsColumn(t *testing.T) {
	c := pgChainAt(t, 78)

	ins := "INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code, guardrail_truncated) VALUES ('u1','chat','m','m',200,true)"
	require.Error(t, c.db.Exec(ins).Error, "write with guardrail_truncated unexpectedly succeeded on the pre-000079 schema")

	c.steps(t, 1)
	require.NoError(t, c.db.Exec(ins).Error, "post-000079 write")

	var flagged int
	require.NoError(t, c.db.Raw("SELECT COUNT(*) FROM usage_logs WHERE request_id = 'u1' AND guardrail_truncated = true").Scan(&flagged).Error)
	require.Equal(t, 1, flagged, "guardrail_truncated did not round-trip")
}

// Rollback removes the column; re-running the up migration restores it.
func TestTruncatedMigrationRollbackAndReUpgrade(t *testing.T) {
	c := pgChainAt(t, 78)
	c.steps(t, 1)
	require.True(t, c.db.Migrator().HasColumn("usage_logs", truncatedColumn), "up migration did not add the column")

	c.steps(t, -1)
	require.False(t, c.db.Migrator().HasColumn("usage_logs", truncatedColumn), "down migration left guardrail_truncated behind")

	c.steps(t, 1)
	require.True(t, c.db.Migrator().HasColumn("usage_logs", truncatedColumn), "re-up migration did not restore the column")
}

// Model parity: with the column present (deployed table simulated via
// AutoMigrate minus the column, then the real 000079 applied), full gorm
// writes round-trip the flag — usage logging cannot break on a missing
// column.
func TestUsageGuardrailTruncatedModelWriteAfterUpgrade(t *testing.T) {
	_, db := scratchPG(t)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	require.NoError(t, db.Exec("ALTER TABLE usage_logs DROP COLUMN guardrail_truncated").Error, "simulate deployed schema")

	pre := model.UsageLog{RequestID: "pre", RouteType: "chat", ModelRequested: "m", ModelUsed: "m",
		StatusCode: 200, Currency: "CNY", GuardrailTruncated: true}
	require.Error(t, db.Create(&pre).Error, "model write unexpectedly succeeded without the column")

	up, err := os.ReadFile("../../migrations/postgres/000079_usage_guardrail_truncated.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(up)).Error, "apply 000079")

	row := model.UsageLog{RequestID: "post", RouteType: "chat", ModelRequested: "m", ModelUsed: "m",
		StatusCode: 200, Currency: "CNY", GuardrailTriggered: true, GuardrailRule: "r", GuardrailTruncated: true}
	require.NoError(t, db.Create(&row).Error, "post-migration model write")

	var back model.UsageLog
	require.NoError(t, db.First(&back, "request_id = ?", "post").Error)
	if !back.GuardrailTruncated || !back.GuardrailTriggered || back.GuardrailRule != "r" {
		t.Fatalf("round-trip lost guardrail flags: %+v", back)
	}
}
