package model

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 000150 makes usage_logs a table partitioned by month where it is empty,
// and its down merges the months back into a plain table. These tests apply
// both on the real chain. None of them is parallel: each takes its scratch
// database from dialecttest.PG, which moves the working directory.

// usageLayout is what says whether usage_logs is the partitioned table or
// the plain one: the keys.
type usageLayout struct {
	relkind     string
	primaryKey  string
	unique      []string // the unique indexes, by definition
	partitions  int64
	sequenceFor string
}

func readUsageLayout(t *testing.T, db *gorm.DB) usageLayout {
	t.Helper()
	var l usageLayout
	require.NoError(t, db.Raw("SELECT c.relkind::text FROM pg_class c WHERE c.oid = to_regclass('usage_logs')").Scan(&l.relkind).Error)
	require.NoError(t, db.Raw("SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'usage_logs'::regclass AND contype = 'p'").Scan(&l.primaryKey).Error)
	require.NoError(t, db.Raw(`SELECT regexp_replace(regexp_replace(pg_get_indexdef(i.indexrelid), ' ON ONLY ', ' ON '), 'public\.', '')
		FROM pg_index i WHERE i.indrelid = 'usage_logs'::regclass AND i.indisunique AND NOT i.indisprimary ORDER BY 1`).Scan(&l.unique).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_inherits WHERE inhparent = 'usage_logs'::regclass`).Scan(&l.partitions).Error)
	require.NoError(t, db.Raw(`SELECT d.refobjid::regclass::text FROM pg_depend d
		WHERE d.classid = 'pg_class'::regclass AND d.objid = 'usage_logs_id_seq'::regclass AND d.deptype = 'a'`).Scan(&l.sequenceFor).Error)
	return l
}

var (
	usagePartitioned = usageLayout{
		relkind:     "p",
		primaryKey:  "PRIMARY KEY (id, created_at)",
		unique:      []string{"CREATE UNIQUE INDEX " + "idx_usage_logs_event_id_created_at" + " ON usage_logs USING btree (event_id, created_at)"},
		partitions:  9, // last month, the current one, six ahead, and the default
		sequenceFor: "usage_logs",
	}
	usagePlain = usageLayout{
		relkind:     "r",
		primaryKey:  "PRIMARY KEY (id)",
		unique:      []string{"CREATE UNIQUE INDEX idx_usage_logs_event_id ON usage_logs USING btree (event_id)"},
		partitions:  0,
		sequenceFor: "usage_logs",
	}
)

func insertUsageRow(t *testing.T, db *gorm.DB, requestID, eventID, createdAt string) {
	t.Helper()
	eventIDExpr := "NULL"
	if eventID != "" {
		eventIDExpr = "'" + eventID + "'"
	}
	require.NoError(t, db.Exec(fmt.Sprintf(`INSERT INTO usage_logs (request_id, event_id, route_type, model_requested, model_used, status_code, created_at)
		VALUES ('%s', %s, 'openai', 'm', 'm', 200, '%s'::timestamptz)`, requestID, eventIDExpr, createdAt)).Error)
}

// usageRowsText is every row of usage_logs as the server prints it.
func usageRowsText(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []string
	require.NoError(t, db.Raw("SELECT t::text FROM usage_logs t ORDER BY id").Scan(&rows).Error)
	return rows
}

// The chain leaves usage_logs partitioned: the keys carry created_at, the
// months around now exist, ids come from the same sequence as before.
func TestUsagePartitionsMigration_ChainLeavesTheTablePartitioned(t *testing.T) {
	pg, m := pgAtVersion(t, 150)
	assert.Equal(t, usagePartitioned, readUsageLayout(t, pg.DB))

	// Down: the months are merged back into the plain table the chain knew
	// before — what the earlier migrations, and a binary from before the
	// change, expect.
	require.NoError(t, m.Steps(-1), "150 down must apply cleanly")
	assert.Equal(t, usagePlain, readUsageLayout(t, pg.DB))

	// Up again, the table still empty: partitioned once more.
	require.NoError(t, m.Migrate(150))
	assert.Equal(t, usagePartitioned, readUsageLayout(t, pg.DB))
}

// Down keeps every row, every column; and a table that holds rows is left
// plain on the way up again, for the operator to partition with the command.
func TestUsagePartitionsMigration_DownKeepsEveryRow(t *testing.T) {
	pg, m := pgAtVersion(t, 150)
	db := pg.DB
	now := time.Now().UTC()
	require.NoError(t, db.Exec(`CREATE TABLE usage_logs_2025_06 PARTITION OF usage_logs
		FOR VALUES FROM ('2025-06-01 00:00:00+00') TO ('2025-07-01 00:00:00+00')`).Error)
	insertUsageRow(t, db, "r-1", "evt-1", "2025-06-15T10:00:00Z")
	insertUsageRow(t, db, "r-2", "evt-2", now.Format(time.RFC3339Nano))
	var where []string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM usage_logs ORDER BY id").Scan(&where).Error)
	require.Equal(t, []string{"usage_logs_2025_06", fmt.Sprintf("usage_logs_%d_%02d", now.Year(), int(now.Month()))}, where, "the rows are in partitions of their own")
	before := usageRowsText(t, db)

	require.NoError(t, m.Steps(-1), "150 down must apply cleanly")
	assert.Equal(t, usagePlain, readUsageLayout(t, pg.DB))
	assert.Equal(t, before, usageRowsText(t, db), "every row, every column")

	require.NoError(t, m.Migrate(150), "150 up applies to a table that holds rows, and leaves it plain")
	assert.Equal(t, usagePlain, readUsageLayout(t, pg.DB))
	assert.Equal(t, before, usageRowsText(t, db))
}

// Down has to make event_id unique on its own again. Where one event has
// two rows — possible on the partitioned table, which knows an event by its
// id and its time — it stops: nothing is merged, nothing is dropped, and
// the table is as it was.
func TestUsagePartitionsMigration_DownRefusesADuplicatedEvent(t *testing.T) {
	pg, m := pgAtVersion(t, 150)
	db := pg.DB
	insertUsageRow(t, db, "r-1", "evt-1", "2026-12-10T10:00:00Z")
	insertUsageRow(t, db, "r-2", "evt-1", "2026-12-11T10:00:00Z")
	before := usageRowsText(t, db)

	err := m.Steps(-1)
	require.Error(t, err, "two rows of one event cannot be told apart by the plain table")
	assert.Contains(t, err.Error(), "idx_usage_logs_event_id")

	assert.Equal(t, usagePartitioned, readUsageLayout(t, pg.DB), "still partitioned")
	assert.Equal(t, before, usageRowsText(t, db), "and every row is still there")
}
