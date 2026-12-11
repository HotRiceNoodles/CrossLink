//go:build integration

package dialect

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgres_EnsureMonthlyPartitions(t *testing.T) {
	db, _ := setupPGTestDB(t)

	d := NewPostgresDialect(DBConfig{Driver: "postgres"})
	ctx := context.Background()

	// The mcp_tool_call_logs table should be partitioned after migrations
	err := d.EnsureMonthlyPartitions(ctx, db, "mcp_tool_call_logs", 3)
	require.NoError(t, err)

	// Verify partitions were created in pg_catalog
	now := time.Now()
	for i := 0; i < 3; i++ {
		tm := now.AddDate(0, i, 0)
		partName := fmt.Sprintf("mcp_tool_call_logs_%d_%02d", tm.Year(), tm.Month())
		var count int64
		db.Raw(
			"SELECT count(*) FROM pg_catalog.pg_inherits i JOIN pg_catalog.pg_class c ON i.inhrelid = c.oid WHERE c.relname = ?",
			partName,
		).Scan(&count)
		assert.Equal(t, int64(1), count, "partition %q should exist", partName)
	}

	// Verify default partition exists
	var defaultCount int64
	db.Raw(
		"SELECT count(*) FROM pg_catalog.pg_inherits i JOIN pg_catalog.pg_class c ON i.inhrelid = c.oid WHERE c.relname = 'mcp_tool_call_logs_default'",
	).Scan(&defaultCount)
	assert.Equal(t, int64(1), defaultCount, "default partition should exist")

	t.Log("OK: PostgreSQL EnsureMonthlyPartitions created correct partitions")
}

func TestPostgres_PartitionRouting(t *testing.T) {
	db, _ := setupPGTestDB(t)

	d := NewPostgresDialect(DBConfig{Driver: "postgres"})
	ctx := context.Background()
	require.NoError(t, d.EnsureMonthlyPartitions(ctx, db, "mcp_tool_call_logs", 3))

	// Insert a row in the current month
	now := time.Now()
	err := db.Exec(
		"INSERT INTO mcp_tool_call_logs (request_id, server_id, server_name, tool_name, status, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		"req-partition-test", 1, "test-server", "test-tool", 1, now,
	).Error
	require.NoError(t, err)

	// Verify it's queryable from the parent table
	var count int64
	db.Raw("SELECT count(*) FROM mcp_tool_call_logs WHERE request_id = ?", "req-partition-test").Scan(&count)
	assert.Equal(t, int64(1), count, "row should be queryable from parent table")

	db.Exec("DELETE FROM mcp_tool_call_logs WHERE request_id = ?", "req-partition-test")

	t.Log("OK: PostgreSQL partition routing works correctly")
}
