package usagepart

// Against a real PostgreSQL server. None of these is parallel: each takes
// its scratch database from dialecttest.PG, which moves the working
// directory.

import (
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// On the schema the migrations build, usage_logs is partitioned from the
// start: the keys carry created_at, every index and foreign key of the plain
// table is there under its own name, the months around now exist, and a row
// lands in the partition of its month.
func TestLayout_FreshInstallIsPartitioned(t *testing.T) {
	db := dialecttest.PG(t).DB

	layout, err := Inspect(t.Context(), db)
	require.NoError(t, err)
	assert.Equal(t, Layout{Exists: true, Partitioned: true}, layout)

	snap := takeSnapshot(t, db)
	assert.Equal(t, "PRIMARY KEY (id, created_at)", snap.primaryKey)
	assert.Equal(t, map[string]string{
		"usage_logs_pkey": "CREATE UNIQUE INDEX usage_logs_pkey ON usage_logs USING btree (id, created_at)",
		EventIDIndex:      "CREATE UNIQUE INDEX " + EventIDIndex + " ON usage_logs USING btree (event_id, created_at)",
	}, snap.uniqueIndexes, "the two keys, and no unique index without created_at")
	assert.Len(t, snap.indexes, 24, "the primary key, the unique index and the 22 others")
	assert.Contains(t, snap.indexes, "idx_usage_logs_created_at")
	assert.Equal(t, map[string]string{
		"usage_logs_api_key_id_fkey":  "FOREIGN KEY (api_key_id) REFERENCES api_keys(id) ON DELETE SET NULL",
		"usage_logs_org_id_fkey":      "FOREIGN KEY (org_id) REFERENCES organizations(id)",
		"usage_logs_provider_id_fkey": "FOREIGN KEY (provider_id) REFERENCES providers(id) ON DELETE SET NULL",
		"usage_logs_team_id_fkey":     "FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE SET NULL",
	}, snap.foreignKeys)
	assert.Equal(t, "usage_logs.id", snap.sequenceOwner, "ids keep coming from the sequence the plain table used")
	assert.Equal(t, "DEFAULT", snap.bounds[DefaultPartition])

	now := time.Now().UTC()
	current := MonthOf(now)
	assert.Equal(t, monthsBetween(current.Add(-1), current.Add(monthsAhead)), snap.months,
		"last month's and six past the current")

	for _, tc := range []struct {
		name string
		at   time.Time
		want string
	}{
		{"now", now, current.Partition()},
		{"the first instant of the month", current.Time, current.Partition()},
		{"the last instant before the next month", current.End().Add(-time.Microsecond), current.Partition()},
		{"six months ahead", now.AddDate(0, monthsAhead, 0), current.Add(monthsAhead).Partition()},
		{"far in the past", time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC), DefaultPartition},
		{"far in the future", now.AddDate(2, 0, 0), DefaultPartition},
	} {
		id := insertUsageAt(t, db, tc.at.Format(time.RFC3339Nano))
		assert.Equal(t, tc.want, partitionOf(t, db, id), "%s", tc.name)
	}
}

// A usage_logs that already held rows when migration 150 ran is left alone
// by it, and the command converts it: every row is in the partition of its
// month with the id and the created_at it had, and the table looks exactly
// like the one the migration builds.
func TestConvert_PlainTableWithRows(t *testing.T) {
	// PostgreSQL keeps microseconds: a time with more would not read back equal.
	now := time.Now().UTC().Truncate(time.Microsecond)
	rows := []time.Time{
		time.Date(2025, time.June, 15, 10, 0, 0, 0, time.UTC),
		time.Date(2025, time.July, 31, 23, 59, 59, 0, time.UTC), // the last second of its month
		now.AddDate(0, -2, 0).Truncate(time.Microsecond),
		now,
	}
	times := make([]string, len(rows))
	for i, at := range rows {
		times[i] = at.Format(time.RFC3339Nano)
	}
	db := plainUsageLogs(t, times...).DB
	assert.Equal(t, Layout{Exists: true}, layoutOf(t, db), "migration 150 left the table alone: it holds rows")

	rep, err := Convert(t.Context(), db, ConvertOptions{BatchSize: 3, DropLegacy: true})
	require.NoError(t, err)
	assert.Equal(t, Layout{Exists: true}, rep.Layout)
	assert.False(t, rep.AlreadyDone)
	assert.EqualValues(t, len(rows), rep.Rows)
	assert.EqualValues(t, len(rows), rep.Copied)
	assert.False(t, rep.LegacyKept)
	assert.Contains(t, rep.Months, MonthOf(rows[0]), "the oldest row's month is ready too")
	assert.Contains(t, rep.Months, MonthOf(now).Add(monthsAhead))
	assert.Equal(t, Layout{Exists: true, Partitioned: true}, layoutOf(t, db))

	// ids and created_at as they were, every column across, each in the
	// partition of its month.
	var count int64
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&count).Error)
	assert.EqualValues(t, len(rows), count, "no row twice")
	for i, at := range rows {
		var createdAt time.Time
		var requestID string
		var statusCode int
		require.NoError(t, db.Raw("SELECT created_at, request_id, status_code FROM usage_logs WHERE id = ?", i+1).
			Row().Scan(&createdAt, &requestID, &statusCode), "row %d", i+1)
		assert.True(t, createdAt.Equal(at), "row %d: created_at %s, want %s", i+1, createdAt, at)
		assert.Equal(t, "req-"+times[i], requestID, "every column came across")
		assert.Equal(t, 200, statusCode)
		assert.Equal(t, MonthOf(at).Partition(), partitionOf(t, db, int64(i+1)), "the row of %s", at)
	}

	// A row written now — what the gateway does from the swap on — gets the
	// next id of the same sequence and its own month.
	id := insertUsageAt(t, db, now.Format(time.RFC3339Nano))
	assert.Equal(t, int64(len(rows)+1), id)
	assert.Equal(t, MonthOf(now).Partition(), partitionOf(t, db, id))

	// The conversion's bookkeeping is closed.
	var setting int64
	require.NoError(t, db.Raw("SELECT count(*) FROM system_settings WHERE key IN (?, ?)", cursorKey, doneKey).Scan(&setting).Error)
	assert.EqualValues(t, 1, setting, "the marker is set and the cursor is gone")

	// What the migration builds for a fresh install, the command builds for
	// a table that held rows.
	compareWithFresh(t, db)
}

// A conversion that is interrupted keeps what it copied and its place; run
// again it finishes, and no row is copied twice.
func TestConvert_ResumesWhereItStopped(t *testing.T) {
	times := make([]string, 7)
	for i := range times {
		times[i] = time.Date(2026, time.March, 2+i, 8, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	}
	db := plainUsageLogs(t, times...).DB
	ctx, cancel := context.WithCancel(t.Context())

	// Stopped after the first batch of two rows was committed.
	rep, err := Convert(ctx, db, ConvertOptions{BatchSize: 2, Progress: func(int64) { cancel() }})
	require.Error(t, err)
	assert.EqualValues(t, 2, rep.Copied)
	assert.True(t, rep.LegacyKept)
	assert.Contains(t, err.Error(), "run the conversion again to resume")

	cancel()
	assert.Equal(t, Layout{Exists: true, Partitioned: true, Legacy: true}, layoutOf(t, db))
	assert.EqualValues(t, 2, cursorOf(t, db))
	var count int64
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&count).Error)
	assert.EqualValues(t, 2, count)

	// The gateway keeps writing meanwhile.
	live := insertUsageAt(t, db, time.Now().UTC().Format(time.RFC3339Nano))

	rep, err = Convert(t.Context(), db, ConvertOptions{BatchSize: 3})
	require.NoError(t, err)
	assert.EqualValues(t, 5, rep.Copied, "the rows after the cursor")
	assert.True(t, rep.LegacyKept, "kept unless asked to drop")
	assert.EqualValues(t, 0, cursorOf(t, db))
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&count).Error)
	assert.EqualValues(t, 8, count, "seven copied, one written live")
	assert.Equal(t, MonthOf(time.Now().UTC()).Partition(), partitionOf(t, db, live))

	rep, err = Convert(t.Context(), db, ConvertOptions{DropLegacy: true})
	require.NoError(t, err)
	assert.EqualValues(t, 0, rep.Copied, "nothing left to copy")
	assert.False(t, rep.LegacyKept)
	assert.Equal(t, Layout{Exists: true, Partitioned: true}, layoutOf(t, db))
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&count).Error)
	assert.EqualValues(t, 8, count)
	compareWithFresh(t, db)
}

// A dry run reports what is there and changes nothing.
func TestConvert_DryRunChangesNothing(t *testing.T) {
	db := plainUsageLogs(t, "2025-09-03T00:00:00Z", "2026-12-01T00:00:00Z").DB

	rep, err := Convert(t.Context(), db, ConvertOptions{DryRun: true, DropLegacy: true})
	require.NoError(t, err)
	assert.EqualValues(t, 2, rep.Rows)
	assert.Equal(t, Layout{Exists: true}, rep.Layout)
	assert.Equal(t, "2025-09-03 00:00:00 +0000 UTC", rep.From.UTC().String())
	assert.Equal(t, "2026-12-01 00:00:00 +0000 UTC", rep.Until.UTC().String())
	assert.Equal(t, monthsBetween(MonthOf(rep.From), MonthOf(time.Now()).Add(monthsAhead)), rep.Months,
		"the rows' months, three past the newest, and what the renewal keeps")
	assert.Zero(t, rep.Copied)

	assert.Equal(t, Layout{Exists: true}, layoutOf(t, db))
	assert.EqualValues(t, 0, cursorOf(t, db))
}

// Nothing to do on what the migration already partitioned; a plain table
// next to a leftover usage_logs_legacy is refused before anything changes.
func TestConvert_RefusesWhatItCannotLayOut(t *testing.T) {
	db := dialecttest.PG(t).DB
	rep, err := Convert(t.Context(), db, ConvertOptions{DropLegacy: true})
	require.NoError(t, err)
	assert.True(t, rep.AlreadyDone)
	assert.Equal(t, Layout{Exists: true, Partitioned: true}, layoutOf(t, db))

	db = plainUsageLogs(t, "2026-12-01T00:00:00Z").DB
	require.NoError(t, db.Exec("CREATE TABLE usage_logs_legacy (LIKE usage_logs INCLUDING ALL)").Error)
	rep, err = Convert(t.Context(), db, ConvertOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "usage_logs_legacy is already there")
	assert.Equal(t, Layout{Exists: true, Legacy: true}, layoutOf(t, db), "as found")
}

// The renewal makes last month's and six months past the current ready, and
// leaves a plain table alone.
func TestRenew(t *testing.T) {
	db := dialecttest.PG(t).DB
	now := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)

	// What a deployment looks like whose months ran out: none left.
	months, err := Months(t.Context(), db)
	require.NoError(t, err)
	require.NotEmpty(t, months)
	for _, m := range months {
		require.NoError(t, db.Exec("DROP TABLE "+quote(m.Partition())).Error)
	}
	months, err = Months(t.Context(), db)
	require.NoError(t, err)
	require.Empty(t, months)

	require.NoError(t, Renew(t.Context(), db, now))
	snap := takeSnapshot(t, db)
	assert.Equal(t, monthsBetween(MonthOf(now).Add(-1), MonthOf(now).Add(monthsAhead)), snap.months)
	assert.Equal(t, "DEFAULT", snap.bounds[DefaultPartition], "the default partition is there too")

	// A month later: the next month is added, the ones there stay.
	require.NoError(t, Renew(t.Context(), db, now.AddDate(0, 1, 0)))
	snap = takeSnapshot(t, db)
	assert.Equal(t, monthsBetween(MonthOf(now).Add(-1), MonthOf(now).Add(monthsAhead+1)), snap.months)

	// A plain table is left alone.
	plain := plainUsageLogs(t, "2026-12-01T00:00:00Z").DB
	require.NoError(t, Renew(t.Context(), plain, now))
	assert.Equal(t, Layout{Exists: true}, layoutOf(t, plain))
	assert.Empty(t, partitionNames(t, plain))
}

// --- helpers ---------------------------------------------------------------

func layoutOf(t *testing.T, db *gorm.DB) Layout {
	t.Helper()
	layout, err := Inspect(t.Context(), db)
	require.NoError(t, err)
	return layout
}

// plainUsageLogs is a scratch database whose usage_logs is still a plain
// table with rows: the chain at 149, the rows, then migration 150 — which
// leaves a table that holds rows alone.
func plainUsageLogs(t *testing.T, createdAt ...string) *dialecttest.PGDB {
	t.Helper()
	pg := dialecttest.PG(t, dialecttest.NoMigrate())
	m := pg.Migrator(t)
	require.NoError(t, m.Migrate(149))
	for _, at := range createdAt {
		insertUsageAt(t, pg.DB, at)
	}
	require.NoError(t, m.Migrate(150))
	return pg
}

// insertUsageAt writes one usage row created at the given instant and
// returns its id.
func insertUsageAt(t *testing.T, db *gorm.DB, createdAt string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.Raw(`INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code, created_at)
		VALUES (?, 'openai', 'm', 'm', 200, ?::timestamptz) RETURNING id`, "req-"+createdAt, createdAt).Scan(&id).Error)
	return id
}

// partitionOf is the partition the row with that id is stored in.
func partitionOf(t *testing.T, db *gorm.DB, id int64) string {
	t.Helper()
	var name string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM usage_logs WHERE id = ?", id).Scan(&name).Error)
	return name
}

// partitionNames lists every partition of usage_logs.
func partitionNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var names []string
	require.NoError(t, db.Raw(`SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass('usage_logs') ORDER BY c.relname`).Scan(&names).Error)
	return names
}

func cursorOf(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var raw sql.NullString
	require.NoError(t, db.Raw("SELECT value FROM system_settings WHERE key = ?", cursorKey).Scan(&raw).Error)
	if !raw.Valid {
		return 0
	}
	var cursor int64
	_, err := fmt.Sscan(raw.String, &cursor)
	require.NoError(t, err)
	return cursor
}

// snapshot is everything about a partitioned usage_logs that the two ways
// of getting there — the migration and the command — have to agree on.
type snapshot struct {
	primaryKey    string
	uniqueIndexes map[string]string // by name, with the statement that creates it
	indexes       map[string]string // every index of the table, likewise
	foreignKeys   map[string]string // by name, with its definition
	sequenceOwner string
	bounds        map[string]string // every partition by name, with its bound as the server prints it
	months        []Month
}

func takeSnapshot(t *testing.T, db *gorm.DB) snapshot {
	t.Helper()
	var s snapshot
	require.NoError(t, db.Raw("SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'usage_logs'::regclass AND contype = 'p'").
		Scan(&s.primaryKey).Error)

	s.indexes, s.uniqueIndexes = map[string]string{}, map[string]string{}
	pairs := pairsOf(t, db, `SELECT c.relname, pg_get_indexdef(c.oid) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = 'usage_logs'::regclass ORDER BY c.relname`)
	for name, def := range pairs {
		def = strings.ReplaceAll(strings.ReplaceAll(def, " ON ONLY ", " ON "), "public.", "")
		s.indexes[name] = def
		if strings.Contains(def, "CREATE UNIQUE INDEX ") {
			s.uniqueIndexes[name] = def
		}
	}

	s.foreignKeys = pairsOf(t, db, `SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'usage_logs'::regclass AND contype = 'f'`)

	require.NoError(t, db.Raw(`SELECT d.refobjid::regclass::text || '.' || a.attname
		FROM pg_depend d JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
		WHERE d.classid = 'pg_class'::regclass AND d.objid = 'usage_logs_id_seq'::regclass AND d.deptype = 'a'`).Scan(&s.sequenceOwner).Error)

	s.bounds = pairsOf(t, db, `SELECT c.relname, pg_get_expr(c.relpartbound, c.oid) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass('usage_logs') ORDER BY c.relname`)
	months, err := Months(t.Context(), db)
	require.NoError(t, err)
	s.months = months

	return s
}

// pairsOf runs a two-column query into a map.
func pairsOf(t *testing.T, db *gorm.DB, query string) map[string]string {
	t.Helper()
	pairs := map[string]string{}
	rows, err := db.Raw(query).Rows()
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, def sql.NullString
		require.NoError(t, rows.Scan(&name, &def))
		pairs[name.String] = def.String
	}
	require.NoError(t, rows.Err())
	return pairs
}

// compareWithFresh checks a converted usage_logs against what the migration
// builds for a fresh install: same keys, same indexes, same foreign keys,
// same sequence, and the same bounds for every month both have.
func compareWithFresh(t *testing.T, converted *gorm.DB) {
	t.Helper()
	fresh := takeSnapshot(t, dialecttest.PG(t).DB)
	got := takeSnapshot(t, converted)
	assert.Equal(t, fresh.primaryKey, got.primaryKey)
	assert.Equal(t, fresh.uniqueIndexes, got.uniqueIndexes)
	assert.Equal(t, fresh.indexes, got.indexes)
	assert.Equal(t, fresh.foreignKeys, got.foreignKeys)
	assert.Equal(t, fresh.sequenceOwner, got.sequenceOwner)
	assert.Contains(t, got.bounds, DefaultPartition)
	for name, bound := range fresh.bounds {
		if _, ok := monthPartitionOf(name); ok {
			assert.Equal(t, bound, got.bounds[name], "month %s", name)
		}
	}
}

// readCopy reads an exported copy back: the header line, then one line per
// row.
func readCopy(t *testing.T, file string) []string {
	t.Helper()
	f, err := os.Open(file)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	data, err := io.ReadAll(gz)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	return lines
}
