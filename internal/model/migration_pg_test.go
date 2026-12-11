package model

import (
	"path/filepath"
	"testing"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// pgAtVersion 在一次性 PostgreSQL 库上用真实迁移链迁到 version，返回可继续按步
// 进退的 migrator。不可 t.Parallel（dialecttest.PG / t.Chdir）。
func pgAtVersion(t *testing.T, version uint) (*dialecttest.PGDB, *migrate.Migrate) {
	t.Helper()
	pg := dialecttest.PG(t, dialecttest.NoMigrate())
	t.Chdir(filepath.Join("..", ".."))
	m, err := migrate.New("file://migrations/postgres", pg.URL())
	require.NoError(t, err)
	require.NoError(t, m.Migrate(version))
	t.Cleanup(func() { _, _ = m.Close() })
	return pg, m
}

// insertUsageLog writes a usage row carrying only the columns the real table
// requires (and any extras given), as a row written before the migration under
// test would have been.
func insertUsageLog(t *testing.T, db *gorm.DB, requestID, extraColumns, extraValues string) {
	t.Helper()
	sql := `INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code` +
		extraColumns + `) VALUES ('` + requestID + `', 'openai', 'm', 'm', 200` + extraValues + `)`
	require.NoError(t, db.Exec(sql).Error)
}

// Cache-fidelity acceptance: the 000111 migration must apply cleanly on the
// real pre-migration table and round-trip down.
func TestUsageCacheCreationMigration(t *testing.T) {
	// 105 是 111 之前的最后一个版本（106–110 留给商业 overlay）。
	pg, m := pgAtVersion(t, 105)
	db := pg.DB

	insertUsageLog(t, db, "r1", "", "")
	require.NoError(t, m.Steps(1), "000111 up must apply on the pre-migration shape")

	var zero int64
	require.NoError(t, db.Raw(`SELECT cache_creation_tokens FROM usage_logs WHERE request_id='r1'`).Scan(&zero).Error)
	require.Zero(t, zero, "rows written before the migration read back the column default")

	require.NoError(t, m.Steps(-1), "000111 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("usage_logs", "cache_creation_tokens"))
}

// Prompt-cache price observability: the 000118 migration must apply cleanly on
// the pre-migration table, leave existing rows NULL (= "not recorded", never 0)
// and round-trip down.
func TestUsageCacheDiscountMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 117)
	db := pg.DB

	// A legacy row that predates the column.
	// A legacy row that predates the column.
	insertUsageLog(t, db, "legacy", ", cache_read_tokens", ", 500")
	require.NoError(t, m.Steps(1), "000118 up must apply on the pre-migration shape")

	// The legacy row reads back NULL, not a fabricated 0.
	var legacy struct {
		CacheDiscount *float64
	}
	require.NoError(t, db.Raw(`SELECT cache_discount FROM usage_logs WHERE request_id='legacy'`).Scan(&legacy).Error)
	require.Nil(t, legacy.CacheDiscount, "rows written before the migration must stay NULL (not recorded)")

	// A new row stores the signed value with the precision the UI relies on.
	insertUsageLog(t, db, "new", ", cache_discount", ", -0.01234567")
	var fresh struct {
		CacheDiscount *float64
	}
	require.NoError(t, db.Raw(`SELECT cache_discount FROM usage_logs WHERE request_id='new'`).Scan(&fresh).Error)
	require.NotNil(t, fresh.CacheDiscount)
	require.InDelta(t, -0.01234567, *fresh.CacheDiscount, 1e-9)

	require.NoError(t, m.Steps(-1), "000118 down must apply cleanly")
}

// Cache-fidelity acceptance for the 1h write tier: the 000119 migration must
// apply cleanly on the real pre-migration table and round-trip down.
func TestUsageCacheCreation1hMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 118)
	db := pg.DB

	insertUsageLog(t, db, "r1", "", "")
	require.NoError(t, m.Steps(1), "000119 up must apply cleanly")

	var zero int64
	require.NoError(t, db.Raw(`SELECT cache_creation_1h_tokens FROM usage_logs WHERE request_id='r1'`).Scan(&zero).Error)
	require.Zero(t, zero)

	require.NoError(t, m.Steps(-1), "000119 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("usage_logs", "cache_creation_1h_tokens"))
}

// The 000120 migration must apply cleanly on both real pre-migration tables
// and round-trip down.
func TestDataLensPromptCacheInputMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 119)
	db := pg.DB

	tables := []string{"datalens_hourly_metrics", "datalens_daily_metrics"}
	for table, bucket := range map[string]string{
		"datalens_hourly_metrics": "hour_bucket",
		"datalens_daily_metrics":  "day_bucket",
	} {
		require.NoError(t, db.Exec(`INSERT INTO `+table+` (org_id, agg_level, `+bucket+`, input_tokens) VALUES (0, 'global', now(), 100)`).Error)
	}
	require.NoError(t, m.Steps(1), "000120 up must apply cleanly")

	for _, table := range tables {
		var zero int64
		require.NoError(t, db.Raw(`SELECT prompt_cache_input_tokens FROM `+table).Scan(&zero).Error)
		require.Zero(t, zero)
	}

	require.NoError(t, m.Steps(-1), "000120 down must apply cleanly")
	for _, table := range tables {
		require.False(t, db.Migrator().HasColumn(table, "prompt_cache_input_tokens"))
	}
}
