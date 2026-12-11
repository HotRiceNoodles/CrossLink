package dialect

// M3-A rule-versions migration (000080) regressions, on a scratch PostgreSQL
// database with the chain replayed by golang-migrate — the same files, in the
// same order, as in production:
//
//   - fresh install: 000080 applies cleanly on the chain before it and, with
//     no rules yet, backfills nothing;
//   - deployed upgrade: rules that predate versioning get version=1 and a
//     'migrate' snapshot (the backfill), and the backfill does not duplicate
//     history when replayed;
//   - rollback/re-upgrade: down removes the artifacts and keeps the rules, up
//     restores them and regenerates the backfill;
//   - gorm history-model parity: rows written by the migration read back
//     through the model.

import (
	"fmt"
	"testing"

	"github.com/crosslink/internal/guardrail"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ruleVersionsVersion is the migration that introduces rule versioning.
const ruleVersionsVersion = 80

func ruleVersionColumnPresent(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	return db.Migrator().HasColumn("guardrail_rules", "version")
}

func countRows(t *testing.T, db *gorm.DB, query string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query).Scan(&n).Error)
	return n
}

func seedRule(t *testing.T, db *gorm.DB, name, keyword string) {
	t.Helper()
	cfg := fmt.Sprintf(`{"blocklist":["%s"]}`, keyword)
	require.NoError(t, db.Exec(`INSERT INTO guardrail_rules (org_id, name, type, direction, enabled, config, severity, action)
		VALUES (NULL, ?, 'keyword_filter', 'both', true, ?, 'medium', 'block')`, name, cfg).Error, "seed rule")
}

func TestM3RuleVersionsMigrationChain(t *testing.T) {
	t.Run("fresh_install", func(t *testing.T) {
		c := pgChainAt(t, ruleVersionsVersion-1)

		// The chain before the migration must NOT contain the version artifacts
		// (duplicate-column fault class from round-12).
		require.False(t, ruleVersionColumnPresent(t, c.db), "previous chain already contains guardrail_rules.version — fresh installs would fail with duplicate column")
		c.steps(t, 1)
		require.True(t, ruleVersionColumnPresent(t, c.db), "version column missing after migration")
		require.Zero(t, countRows(t, c.db, `SELECT COUNT(*) FROM guardrail_rule_versions`), "fresh install must not backfill anything (no rules yet)")
		require.NoError(t, c.db.Raw(`SELECT rule_version FROM guardrail_alert_logs LIMIT 0`).Error, "alert_logs.rule_version missing")
	})

	t.Run("deployed_upgrade_backfill", func(t *testing.T) {
		c := pgChainAt(t, ruleVersionsVersion-1)
		seedRule(t, c.db, "pre-existing one", "OLDKEYA")
		seedRule(t, c.db, "pre-existing two", "OLDKEYB")

		c.steps(t, 1) // the new migration

		require.EqualValues(t, 2, countRows(t, c.db, `SELECT COUNT(*) FROM guardrail_rules WHERE version = 1`), "both pre-existing rules must be at version 1")
		require.EqualValues(t, 2, countRows(t, c.db, `SELECT COUNT(*) FROM guardrail_rule_versions WHERE change_kind = 'migrate'`), "backfill must snapshot both rules")

		// gorm model parity: migration-written rows read back with the
		// original config.
		var hist guardrail.GuardrailRuleVersion
		require.NoError(t, c.db.Where("change_kind = 'migrate'").Order("rule_id ASC").First(&hist).Error, "history model round-trip")
		require.EqualValues(t, 1, hist.Version)
		require.Contains(t, string(hist.Config), "OLDKEYA")

		// Replay safety of the BACKFILL: golang-migrate never re-applies a
		// migration file, but a database that lost its version marker replays
		// 000080 — the backfill INSERT carries a NOT EXISTS guard, so the
		// snapshot must not be taken twice.
		c.forgetApplied(t, ruleVersionsVersion-1)
		c.steps(t, 1)
		require.EqualValues(t, 2, countRows(t, c.db, `SELECT COUNT(*) FROM guardrail_rule_versions`), "replaying the backfill must not duplicate history rows")
	})

	t.Run("down_and_reup", func(t *testing.T) {
		c := pgChainAt(t, ruleVersionsVersion-1)
		seedRule(t, c.db, "pre-existing one", "OLDKEYA")
		c.steps(t, 1)

		c.steps(t, -1) // down: artifacts removed
		require.False(t, ruleVersionColumnPresent(t, c.db), "version column must be dropped on down")
		require.EqualValues(t, 1, countRows(t, c.db, `SELECT COUNT(*) FROM guardrail_rules`), "down must keep the rule rows")

		c.steps(t, 1) // up again: artifacts restored, backfill regenerated
		require.EqualValues(t, 1, countRows(t, c.db, `SELECT COUNT(*) FROM guardrail_rule_versions WHERE change_kind = 'migrate'`), "re-upgrade must regenerate the backfill")
	})
}
