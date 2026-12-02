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

func TestUsageCacheCreation1hMigrationSQLite(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	require.NoError(t, db.Exec(`CREATE TABLE usage_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		request_id TEXT NOT NULL DEFAULT '',
		cache_creation_tokens INTEGER NOT NULL DEFAULT 0
	)`).Error)

	up, err := os.ReadFile(filepath.Join("..", "..", "migrations", "sqlite", "000119_usage_cache_creation_1h.up.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(up)).Error, "000119 up migration must apply cleanly")

	var zero int64
	require.NoError(t, db.Raw(`INSERT INTO usage_logs (request_id) VALUES ('r1')`).Error)
	require.NoError(t, db.Raw(`SELECT cache_creation_1h_tokens FROM usage_logs WHERE request_id='r1'`).Scan(&zero).Error)
	require.Zero(t, zero)

	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "sqlite", "000119_usage_cache_creation_1h.down.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(down)).Error, "000119 down migration must apply cleanly")
}

func TestDataLensPromptCacheInputMigrationSQLite(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	require.NoError(t, db.Exec(`CREATE TABLE datalens_hourly_metrics (id INTEGER PRIMARY KEY AUTOINCREMENT, input_tokens BIGINT NOT NULL DEFAULT 0)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE datalens_daily_metrics (id INTEGER PRIMARY KEY AUTOINCREMENT, input_tokens BIGINT NOT NULL DEFAULT 0)`).Error)

	up, err := os.ReadFile(filepath.Join("..", "..", "migrations", "sqlite", "000120_datalens_prompt_cache_input.up.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(up)).Error, "000120 up migration must apply cleanly")

	for _, table := range []string{"datalens_hourly_metrics", "datalens_daily_metrics"} {
		require.NoError(t, db.Exec(`INSERT INTO `+table+` (input_tokens) VALUES (100)`).Error)
		var zero int64
		require.NoError(t, db.Raw(`SELECT prompt_cache_input_tokens FROM `+table).Scan(&zero).Error)
		require.Zero(t, zero)
	}

	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "sqlite", "000120_datalens_prompt_cache_input.down.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(down)).Error, "000120 down migration must apply cleanly")
}
