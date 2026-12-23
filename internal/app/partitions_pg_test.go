package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// usageLogsChildren is how many partitions usage_logs has.
func usageLogsChildren(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhparent WHERE c.relname = 'usage_logs'").Scan(&n).Error)
	return n
}

// On the schema the migrations build — a plain usage_logs — the renewal
// adds nothing: converting the table is the operator's decision.
// Not parallel: dialecttest.PG moves the working directory.
func TestRenewUsageLogsPartitions_LeavesPlainTableAlone(t *testing.T) {
	pg := dialecttest.PG(t)

	require.NoError(t, renewUsageLogsPartitions(context.Background(), pg.DB, pg.Dia))

	var relkind string
	require.NoError(t, pg.DB.Raw("SELECT relkind FROM pg_class WHERE relname = 'usage_logs'").Scan(&relkind).Error)
	assert.Equal(t, "r", relkind)
	assert.Zero(t, usageLogsChildren(t, pg.DB))
}

// On a partitioned usage_logs the renewal keeps the horizon ahead, and every
// partition covers its whole month: a row on the first day of a month
// five ahead lands in that month's partition, not in the default one.
// Not parallel: dialecttest.PG moves the working directory.
func TestRenewUsageLogsPartitions_OnPartitionedTable(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	// What `crosslink migrate-partition` leaves behind, minus the data copy.
	// The plain table's primary key keeps its name only until the new table
	// is built: a partitioned table's unique constraints must carry the
	// partition key, so the new table starts without one.
	for _, stmt := range []string{
		`ALTER TABLE usage_logs RENAME TO usage_logs_plain`,
		`ALTER TABLE usage_logs_plain RENAME CONSTRAINT usage_logs_pkey TO usage_logs_plain_pkey`,
		`CREATE TABLE usage_logs (LIKE usage_logs_plain INCLUDING DEFAULTS) PARTITION BY RANGE (created_at)`,
		`CREATE TABLE usage_logs_default PARTITION OF usage_logs DEFAULT`,
	} {
		require.NoError(t, db.Exec(stmt).Error, stmt)
	}

	require.NoError(t, renewUsageLogsPartitions(context.Background(), db, pg.Dia))

	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < usageLogsPartitionHorizon; i++ {
		from := month.AddDate(0, i, 0)
		name := fmt.Sprintf("usage_logs_%d_%02d", from.Year(), from.Month())
		var bound string
		require.NoError(t, db.Raw("SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE relname = ?", name).Scan(&bound).Error, name)
		assert.Contains(t, bound, "FROM ('"+from.Format("2006-01-02"), "%s: %s", name, bound)
	}

	// Noon on the 1st of the last month, as a clock time without a zone: the
	// server reads it in the session's zone, the zone the bounds are cut in.
	last := month.AddDate(0, usageLogsPartitionHorizon-1, 0)
	require.NoError(t, db.Exec("INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code, created_at) VALUES ('probe', 'openai', 'm', 'm', 200, '"+last.Format("2006-01-02")+" 12:00:00')").Error)
	var landing string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM usage_logs WHERE request_id = 'probe'").Scan(&landing).Error)
	assert.Equal(t, fmt.Sprintf("usage_logs_%d_%02d", last.Year(), last.Month()), landing, "the row's own monthly partition, not the default")
}
