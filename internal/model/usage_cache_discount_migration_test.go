package model

import (
	"os"
	"path/filepath"
	"testing"

	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Prompt-cache price observability: the 000118 migration must apply cleanly on
// the pre-migration table shape, leave existing rows NULL (= "not recorded",
// never 0) and round-trip down. In-memory DB for the same reason as the 000111
// test (pure DDL; file DBs trip Windows TempDir cleanup locks).
func TestUsageCacheDiscountMigrationSQLite(t *testing.T) {
	t.Parallel()
	// Named single-connection memory DB: a bare ":mem:" collides with the other
	// parallel in-memory tests of this package (second opener gets "out of memory").
	db, err := gorm.Open(sqlite.Open("file:cache_discount_mem?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	// Pre-migration shape, with a legacy row that predates the column.
	require.NoError(t, db.Exec(`CREATE TABLE usage_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		request_id TEXT NOT NULL DEFAULT '',
		cache_read_tokens INTEGER NOT NULL DEFAULT 0
	)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO usage_logs (request_id, cache_read_tokens) VALUES ('legacy', 500)`).Error)

	up, err := os.ReadFile(filepath.Join("..", "..", "migrations", "sqlite", "000118_usage_cache_discount.up.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(up)).Error, "up migration must apply on the pre-migration shape")

	// The legacy row reads back NULL, not a fabricated 0.
	var legacy struct {
		CacheDiscount *float64
	}
	require.NoError(t, db.Raw(`SELECT cache_discount FROM usage_logs WHERE request_id='legacy'`).Scan(&legacy).Error)
	require.Nil(t, legacy.CacheDiscount, "rows written before the migration must stay NULL (not recorded)")

	// A new row stores the signed value with the precision the UI relies on.
	require.NoError(t, db.Exec(`INSERT INTO usage_logs (request_id, cache_discount) VALUES ('new', -0.01234567)`).Error)
	var fresh struct {
		CacheDiscount *float64
	}
	require.NoError(t, db.Raw(`SELECT cache_discount FROM usage_logs WHERE request_id='new'`).Scan(&fresh).Error)
	require.NotNil(t, fresh.CacheDiscount)
	require.InDelta(t, -0.01234567, *fresh.CacheDiscount, 1e-9)

	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "sqlite", "000118_usage_cache_discount.down.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(down)).Error, "down migration must apply cleanly")
}
