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

// usageLogsPartitions lists usage_logs' partitions by name.
func usageLogsPartitions(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var names []string
	require.NoError(t, db.Raw(`SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass('usage_logs') ORDER BY c.relname`).Scan(&names).Error)
	return names
}

// On the schema the migrations build usage_logs is partitioned already, so
// the renewal at startup has nothing to add; it keeps it that way day by day
// (internal/usagepart). A new row lands in the partition of its UTC month.
// Not parallel: dialecttest.PG moves the working directory.
func TestRenewUsageLogsPartitions_OnTheMigratedSchema(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	before := usageLogsPartitions(t, db)
	require.NotEmpty(t, before)

	require.NoError(t, renewUsageLogsPartitions(context.Background(), db, pg.Dia))
	assert.Equal(t, before, usageLogsPartitions(t, db), "nothing to add on the first start")
	require.NoError(t, renewUsageLogsPartitions(context.Background(), db, pg.Dia))
	assert.Equal(t, before, usageLogsPartitions(t, db), "and nothing on the next day")

	require.NoError(t, db.Exec(`INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code)
		VALUES ('probe', 'openai', 'm', 'm', 200)`).Error)
	var landing string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM usage_logs WHERE request_id = 'probe'").Scan(&landing).Error)
	now := time.Now().UTC()
	assert.Equal(t, fmt.Sprintf("usage_logs_%d_%02d", now.Year(), int(now.Month())), landing,
		"the row's own month, not the default partition")
}
