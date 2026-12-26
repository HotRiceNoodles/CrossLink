package app

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/usagepart"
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

// On the schema the migrations build usage_logs is partitioned already. The
// migration cuts the months in UTC — it runs before the statistics zone is
// chosen — so the renewal at startup cuts them again in the session's zone,
// the statistics zone for the gateway, and writes that zone down; the
// partitions keep their names. From then on it has nothing to add, and keeps
// it that way day by day (internal/usagepart). A new row lands in the
// partition of its month, by that zone.
// Not parallel: dialecttest.PG moves the working directory.
func TestRenewUsageLogsPartitions_OnTheMigratedSchema(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	before := usageLogsPartitions(t, db)
	require.NotEmpty(t, before)
	ctx := context.Background()
	cal, err := usagepart.CalendarOf(ctx, db)
	require.NoError(t, err)

	require.NoError(t, renewUsageLogsPartitions(ctx, db, pg.Dia))
	assert.Equal(t, before, usageLogsPartitions(t, db), "the same months, cut in the session's zone")
	zone, recorded, err := usagepart.PartitionZone(ctx, db)
	require.NoError(t, err)
	assert.True(t, recorded, "the zone the months are cut in is written down")
	assert.Equal(t, cal.Zone(), zone)
	require.NoError(t, renewUsageLogsPartitions(ctx, db, pg.Dia))
	assert.Equal(t, before, usageLogsPartitions(t, db), "and nothing on the next day")

	require.NoError(t, db.Exec(`INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code)
		VALUES ('probe', 'openai', 'm', 'm', 200)`).Error)
	var landing string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM usage_logs WHERE request_id = 'probe'").Scan(&landing).Error)
	month, err := cal.Of(ctx, time.Now())
	require.NoError(t, err)
	assert.Equal(t, month.Partition(), landing, "the row's own month, not the default partition")
}
