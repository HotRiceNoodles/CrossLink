package service

import (
	"os"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/usagepart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Against a real PostgreSQL server, on the schema the migrations build — a
// usage_logs partitioned by month, whose unique index is (event_id,
// created_at). Not parallel: dialecttest.PG moves the working directory.

func usageRows(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&n).Error)
	return n
}

// An event that carries its time — every event the gateway submits — is
// recognised when it is replayed, alone or in a batch. A spool line from
// before the time was recorded is not: two reads of it would write two
// different created_at. For those the table is asked whether the row is
// there; a new one is written and keeps the time it was given.
func TestUsageService_ReplayOnThePartitionedTable(t *testing.T) {
	db := dialecttest.PG(t).DB
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	ctx := t.Context()
	at := time.Date(2026, time.December, 23, 12, 0, 0, 123456000, time.UTC)
	event := func(id string) *UsageEntry {
		return &UsageEntry{EventID: id, EventTime: at, RouteType: "openai", ModelRequested: "m", ModelUsed: "m", StatusCode: 200}
	}
	untimed := func(id string) *UsageEntry {
		return &UsageEntry{EventID: id, RouteType: "openai", ModelRequested: "m", ModelUsed: "m", StatusCode: 200}
	}

	// Written, then replayed as the WAL holds it: the same time.
	first := event("evt-1")
	require.NoError(t, svc.LogChecked(ctx, first))
	require.NoError(t, svc.LogChecked(ctx, event("evt-1")))
	assert.EqualValues(t, 1, usageRows(t, db))
	var createdAt time.Time
	require.NoError(t, db.Raw("SELECT created_at FROM usage_logs WHERE event_id = 'evt-1'").Scan(&createdAt).Error)
	assert.True(t, createdAt.Equal(at), "the row's created_at is the event's time")

	// A replay round: the event again, next to a new one.
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{event("evt-1"), event("evt-2")}))
	assert.EqualValues(t, 2, usageRows(t, db))

	// A spool line from before the time was recorded, whose row is there.
	require.NoError(t, svc.LogChecked(ctx, untimed("evt-1")))
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{untimed("evt-1"), untimed("evt-2")}))
	assert.EqualValues(t, 2, usageRows(t, db), "neither was written a second time")

	// One whose row is not there yet is written — and keeps the time it was
	// given, so that writing the same entry again changes nothing.
	new := untimed("evt-3")
	require.NoError(t, svc.LogChecked(ctx, new))
	require.NoError(t, svc.LogChecked(ctx, new))
	assert.EqualValues(t, 3, usageRows(t, db))
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{untimed("evt-4"), untimed("evt-5")}))
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{untimed("evt-4"), untimed("evt-5")}))
	assert.EqualValues(t, 5, usageRows(t, db))
}

// The DataLens cleanup cycle is what applies raw_logs_days. 0 — the default
// — keeps every row. Too short a retention, a missing export directory and
// a plain usage_logs are said once and are not errors: nothing was lost,
// and the next cycle could not do better. Nor does anything go in the first
// warmup after a start: an upgrade compares usage_logs' row count with one
// taken just before, and would take a month dropped in between for lost rows.
func TestDataLensAggregatorAppliesRawLogsRetention(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	exportDir := t.TempDir()
	june2025 := usagepart.Month{Year: 2025, Month: time.June}
	oldMonth := func() {
		// Cut in the session's zone, as the table's own months are.
		cal, err := usagepart.CalendarOf(t.Context(), db)
		require.NoError(t, err)
		require.NoError(t, cal.Ensure(t.Context(), june2025, june2025))
		require.NoError(t, db.Exec(`INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code, created_at)
			VALUES ('old', 'openai', 'm', 'm', 200, '2025-06-15T10:00:00Z'::timestamptz)`).Error)
	}
	partition := func() bool {
		var there bool
		require.NoError(t, db.Raw("SELECT to_regclass(?) IS NOT NULL", june2025.Partition()).Scan(&there).Error)
		return there
	}
	// settled is the aggregator of a process that has been up for longer than
	// the warmup.
	settled := func(days int, exportTo string) *DataLensAggregatorService {
		svc := NewDataLensAggregatorService(db, pg.Dia, config.DataLensConfig{
			Retention: config.DataLensRetention{RawLogsDays: days, ExportDir: exportTo},
		})
		svc.startedAt = time.Now().Add(-2 * svc.retentionWarmup)
		return svc
	}

	oldMonth()
	fresh := settled(120, exportDir)
	fresh.startedAt = time.Now()
	assert.GreaterOrEqual(t, fresh.retentionWarmup, time.Hour, "a whole default interval")
	require.NoError(t, fresh.cleanupRetentionPolicy(t.Context()))
	require.True(t, partition(), "not in the warmup after a start")
	entries, err := os.ReadDir(exportDir)
	require.NoError(t, err)
	assert.Empty(t, entries)

	require.NoError(t, settled(0, exportDir).cleanupRetentionPolicy(t.Context()))
	require.True(t, partition(), "0 keeps the rows for good")

	require.NoError(t, settled(config.RawLogsMinRetentionDays-1, exportDir).cleanupRetentionPolicy(t.Context()))
	assert.True(t, partition(), "below the minimum nothing is dropped")

	require.NoError(t, settled(120, exportDir).cleanupRetentionPolicy(t.Context()))
	assert.False(t, partition(), "a month entirely past the retention goes")
	entries, err = os.ReadDir(exportDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "after its rows were written out")

	oldMonth()
	require.NoError(t, settled(120, "").cleanupRetentionPolicy(t.Context()))
	assert.True(t, partition(), "without a directory to export to the month stays")

	// A usage_logs that is still a plain table.
	plain := plainUsageLogsWithRows(t)
	require.NoError(t, NewDataLensAggregatorService(plain, pg.Dia, config.DataLensConfig{
		Retention: config.DataLensRetention{RawLogsDays: 120, ExportDir: exportDir},
	}).cleanupRetentionPolicy(t.Context()))
	assert.EqualValues(t, 1, usageRows(t, plain))
}

// plainUsageLogsWithRows is a scratch database on the chain as it stands,
// whose usage_logs is still a plain table: it held a row when migration 150
// ran, which leaves such a table alone.
func plainUsageLogsWithRows(t *testing.T) *gorm.DB {
	t.Helper()
	pg := dialecttest.PG(t, dialecttest.NoMigrate())
	m := pg.Migrator(t)
	require.NoError(t, m.Migrate(149))
	require.NoError(t, pg.DB.Exec(`INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code)
		VALUES ('old', 'openai', 'm', 'm', 200)`).Error)
	require.NoError(t, m.Migrate(150))
	var relkind string
	require.NoError(t, pg.DB.Raw("SELECT c.relkind::text FROM pg_class c WHERE c.oid = to_regclass('usage_logs')").Scan(&relkind).Error)
	require.Equal(t, "r", relkind)
	return pg.DB
}
