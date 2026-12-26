package usagepart

// Retention against a real PostgreSQL server: a month is dropped only once
// its rows are exported and the copy is checked. None of these is parallel:
// each takes its scratch database from dialecttest.PG, which moves the
// working directory.

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var (
	june2025      = Month{Year: 2025, Month: time.June}
	july2025      = Month{Year: 2025, Month: time.July}
	august2026    = Month{Year: 2026, Month: time.August}
	december2026  = Month{Year: 2026, Month: time.December}
	retentionNow  = time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)
	retentionDays = 120 // puts the cutoff on 2026-08-25 12:00
)

// withOldMonths is a partitioned usage_logs with a row in June 2025, two in
// July 2025 — long past by retentionNow —, one in August 2026, a month the
// cutoff falls in, and one in the current month. Only those months get a
// partition besides the ones the migration makes.
func withOldMonths(t *testing.T) *gorm.DB {
	t.Helper()
	db := dialecttest.PG(t).DB
	// The month of retentionNow too: the migration's months follow the real
	// clock, which will have moved on.
	for _, m := range []Month{june2025, july2025, august2026, december2026} {
		require.NoError(t, inUTC(t, db).Ensure(t.Context(), m, m))
	}
	for _, at := range []time.Time{
		time.Date(2025, time.June, 15, 10, 0, 0, 0, time.UTC),
		time.Date(2025, time.July, 1, 0, 0, 0, 0, time.UTC),     // the month's first instant
		time.Date(2025, time.July, 31, 23, 59, 59, 0, time.UTC), // the month's last second
		time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC),   // in a month the cutoff falls in
		retentionNow, // in the current month
	} {
		insertUsageAt(t, db, at.Format(time.RFC3339Nano))
	}
	return db
}

// June and July 2025 lie entirely before the cutoff: each is exported, its
// copy checked, and dropped. August 2026 reaches past the cutoff and stays,
// as does the current month.
func TestEnforceRetention_ExportsThenDrops(t *testing.T) {
	db := withOldMonths(t)
	exportDir := t.TempDir()

	rep, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, exportDir)
	require.NoError(t, err)
	require.Len(t, rep.Dropped, 2)
	assert.Equal(t, []Month{june2025, july2025}, []Month{rep.Dropped[0].Month, rep.Dropped[1].Month})
	assert.EqualValues(t, 1, rep.Dropped[0].Rows)
	assert.EqualValues(t, 2, rep.Dropped[1].Rows)

	// Each month's rows were written before its partition went: PostgreSQL's
	// COPY text behind a header naming the partition and its columns.
	for i, rows := range []int{1, 2} {
		file := rep.Dropped[i].File
		assert.Equal(t, exportFile(exportDir, rep.Dropped[i].Month.Partition()), file)
		lines := readCopy(t, file)
		require.Len(t, lines, rows+1, "%s: a header and %d rows", file, rows)
		assert.True(t, len(lines[0]) >= len(copyHeader) && lines[0][:len(copyHeader)] == copyHeader, lines[0])
		assert.Contains(t, lines[0], "\t"+rep.Dropped[i].Month.Partition()+"\t")
		assert.Contains(t, lines[0], "\trequest_id\t")
		assert.Contains(t, lines[0], "\tcreated_at")
	}
	entries, err := os.ReadDir(exportDir)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "the two copies, and nothing half written")

	// The partitions are gone; everything inside the retention is where it
	// was.
	names := partitionNames(t, db)
	assert.NotContains(t, names, june2025.Partition())
	assert.NotContains(t, names, july2025.Partition())
	assert.Contains(t, names, august2026.Partition())
	assert.Contains(t, names, DefaultPartition)
	var where []string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM usage_logs ORDER BY created_at").Scan(&where).Error)
	assert.Equal(t, []string{august2026.Partition(), december2026.Partition()}, where)

	// Again: nothing is left to drop, and the copies are left alone.
	rep, err = EnforceRetention(t.Context(), db, retentionNow, retentionDays, exportDir)
	require.NoError(t, err)
	assert.Empty(t, rep.Dropped)
	entries, err = os.ReadDir(exportDir)
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

// An empty month goes too — its copy holds the header alone.
func TestEnforceRetention_DropsAnEmptyMonth(t *testing.T) {
	db := dialecttest.PG(t).DB
	require.NoError(t, inUTC(t, db).Ensure(t.Context(), june2025, june2025))

	rep, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, []string{june2025.Partition()}, droppedNames(rep))
	assert.EqualValues(t, 0, rep.Dropped[0].Rows)
}

// The default partition is never dropped, however old its rows are.
func TestEnforceRetention_NeverDropsTheDefaultPartition(t *testing.T) {
	db := dialecttest.PG(t).DB
	// Written before any month covers it: it lands in the default partition.
	id := insertUsageAt(t, db, "2024-01-01T00:00:00Z")
	require.Equal(t, DefaultPartition, partitionOf(t, db, id))

	rep, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, rep.Dropped)
	assert.Equal(t, DefaultPartition, partitionOf(t, db, id))
}

// A month is dropped only once its copy is exported and checked. Without a
// directory to write to, or with a copy there that does not match the
// partition, the month stays; the other months are still dropped. A copy
// that does match stands: the month goes without being written again.
func TestEnforceRetention_KeepsAMonthItCannotExport(t *testing.T) {
	t.Run("no directory to write to", func(t *testing.T) {
		db := withOldMonths(t)
		blocked := filepath.Join(t.TempDir(), "not-a-directory")
		require.NoError(t, os.WriteFile(blocked, []byte("a file"), 0o644))

		_, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, blocked)
		require.Error(t, err)
		names := partitionNames(t, db)
		assert.Contains(t, names, june2025.Partition())
		assert.Contains(t, names, july2025.Partition())
	})

	t.Run("a copy that does not match", func(t *testing.T) {
		db := withOldMonths(t)
		exportDir := t.TempDir()
		// What an earlier run leaves when it is cut short while writing the
		// month of two rows: a copy with one.
		writeCopyLines(t, exportFile(exportDir, july2025.Partition()),
			copyHeader+"\t"+july2025.Partition()+"\trequest_id",
			"req-2025-07-01T00:00:00Z\topenai")

		rep, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, exportDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), july2025.Partition()+" kept")
		assert.Contains(t, err.Error(), "holds 1 rows and the partition 2")
		assert.Equal(t, []string{june2025.Partition()}, droppedNames(rep), "the other month still goes")
		assert.Contains(t, partitionNames(t, db), july2025.Partition())
		assert.Equal(t, july2025.Partition(), partitionOf(t, db, insertUsageAt(t, db, "2025-07-02T00:00:00Z")))
	})

	t.Run("a copy that matches", func(t *testing.T) {
		db := withOldMonths(t)
		exportDir := t.TempDir()
		// An earlier run exported July and was stopped before the drop.
		writeCopyLines(t, exportFile(exportDir, july2025.Partition()),
			copyHeader+"\t"+july2025.Partition()+"\trequest_id",
			"req-2025-07-01T00:00:00Z\topenai",
			"req-2025-07-31T23:59:59Z\topenai")

		rep, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, exportDir)
		require.NoError(t, err)
		require.Len(t, rep.Dropped, 2)
		assert.Equal(t, exportFile(exportDir, june2025.Partition()), rep.Dropped[0].File)
		assert.Empty(t, rep.Dropped[1].File, "July used the copy that was already there")
		assert.NotContains(t, partitionNames(t, db), july2025.Partition())
	})
}

// What retention refuses to do: a retention of 0 keeps every row, one below
// the minimum is refused, so are no export directory and a plain table.
// Nothing is dropped on the way.
func TestEnforceRetention_Guards(t *testing.T) {
	db := withOldMonths(t)
	before := partitionNames(t, db)

	rep, err := EnforceRetention(t.Context(), db, retentionNow, 0, "")
	require.NoError(t, err, "0 keeps the rows for good: nothing to export, nothing to drop")
	assert.Empty(t, rep.Dropped)

	_, err = EnforceRetention(t.Context(), db, retentionNow, MinRetentionDays-1, t.TempDir())
	require.ErrorIs(t, err, ErrRetentionTooShort)

	_, err = EnforceRetention(t.Context(), db, retentionNow, retentionDays, "")
	require.ErrorIs(t, err, ErrExportDir)

	plain := plainUsageLogs(t, "2025-06-15T10:00:00Z").DB
	_, err = EnforceRetention(t.Context(), plain, retentionNow, retentionDays, t.TempDir())
	require.ErrorIs(t, err, ErrNotPartitioned)

	assert.Equal(t, before, partitionNames(t, db))
}

// A month that ends exactly on the cutoff is entirely older than the
// retention, and goes.
func TestEnforceRetention_AMonthEndingOnTheCutoffIsOld(t *testing.T) {
	db := dialecttest.PG(t).DB
	require.NoError(t, inUTC(t, db).Ensure(t.Context(), august2026, august2026))
	insertUsageAt(t, db, "2026-08-31T23:59:59Z")
	// Midnight on December 23 minus 113 days is September 1: August's end.
	midnight := time.Date(2026, time.December, 23, 0, 0, 0, 0, time.UTC)

	rep, err := EnforceRetention(t.Context(), db, midnight, 113, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, []string{august2026.Partition()}, droppedNames(rep))

	// A day more keeps it: the cutoff is then August 31, inside the month.
	db = dialecttest.PG(t).DB
	require.NoError(t, inUTC(t, db).Ensure(t.Context(), august2026, august2026))
	insertUsageAt(t, db, "2026-08-31T23:59:59Z")
	rep, err = EnforceRetention(t.Context(), db, midnight, 114, t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, rep.Dropped)
}

// What makes a month old is where its bounds say it ends — the end of the
// month in the zone it was cut in — not where the month of its name ends in
// UTC. March in Shanghai is over at 16:00 UTC on March 31, a month of UTC
// only at midnight; a cutoff between the two drops the one and would keep
// the other.
func TestEnforceRetention_GoesByTheBoundsNotTheName(t *testing.T) {
	db := dialecttest.PG(t).DB
	// The month is cut, and its row written, by a session in Shanghai; the
	// export reads the partition over a connection of its own, so this is
	// committed first.
	shanghai := inZone(t, db, "Asia/Shanghai")
	cal := calendarOf(shanghai, "Asia/Shanghai")
	march := Month{Year: 2026, Month: time.March}
	require.NoError(t, cal.Ensure(t.Context(), march, march))
	end, err := cal.End(t.Context(), march)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, time.March, 31, 16, 0, 0, 0, time.UTC), end)
	insertUsageAt(t, shanghai, end.Add(-time.Second).Format(time.RFC3339Nano))
	require.NoError(t, shanghai.Commit().Error)

	// The cutoff: four hours after the month ended in Shanghai, four before
	// it would have in UTC.
	cutoff := end.Add(4 * time.Hour)
	rep, err := EnforceRetention(t.Context(), inZone(t, db, "Asia/Shanghai"), cutoff.AddDate(0, 0, 90), 90, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, []string{march.Partition()}, droppedNames(rep))
}

// --- helpers ---------------------------------------------------------------

func droppedNames(rep RetentionReport) []string {
	var names []string
	for _, d := range rep.Dropped {
		names = append(names, d.Month.Partition())
	}
	return names
}

// writeCopyLines writes lines to a gzipped copy, the way an export would.
func writeCopyLines(t *testing.T, file string, lines ...string) {
	t.Helper()
	f, err := os.Create(file)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	for _, line := range lines {
		_, err = gz.Write([]byte(line + "\n"))
		require.NoError(t, err)
	}
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
}

// An export is worth its name: the rows of a dropped month load back into
// the table, every column as it was. A row is not expected to be restored by
// the gateway — the copies are the operator's — but they are written for
// exactly this, with PostgreSQL's own COPY.
func TestEnforceRetention_AnExportLoadsBack(t *testing.T) {
	db := withOldMonths(t)
	exportDir := t.TempDir()
	before := tableText(t, db)

	rep, err := EnforceRetention(t.Context(), db, retentionNow, retentionDays, exportDir)
	require.NoError(t, err)
	require.Len(t, rep.Dropped, 2)

	// The months need their partitions again: the rows go where they went
	// before, not into the default partition.
	require.NoError(t, inUTC(t, db).Ensure(t.Context(), june2025, july2025))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	var pgxConn *pgx.Conn
	require.NoError(t, conn.Raw(func(driverConn any) error {
		pgxConn = driverConn.(*stdlib.Conn).Conn()
		return nil
	}))
	for _, d := range rep.Dropped {
		lines := readCopy(t, d.File)
		data := strings.Join(lines[1:], "\n") + "\n"
		tag, err := pgxConn.PgConn().CopyFrom(t.Context(), strings.NewReader(data), "COPY "+quote(Table)+" FROM STDIN (FORMAT text)")
		require.NoError(t, err, d.File)
		require.EqualValues(t, d.Rows, tag.RowsAffected())
	}
	assert.Equal(t, before, tableText(t, db), "every row, every column, as before")

	// Loading a copy twice writes nothing twice: the keys hold.
	_, err = pgxConn.PgConn().CopyFrom(t.Context(), strings.NewReader(strings.Join(readCopy(t, rep.Dropped[0].File)[1:], "\n")+"\n"),
		"COPY "+quote(Table)+" FROM STDIN (FORMAT text)")
	require.Error(t, err, "the same rows again are refused by the primary key, not added")
}

// tableText is every row of usage_logs as the server prints it.
func tableText(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []string
	require.NoError(t, db.Raw("SELECT t::text FROM usage_logs t ORDER BY id").Scan(&rows).Error)
	return rows
}
