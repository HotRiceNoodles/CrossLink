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

	// The months are UTC's: migration 150 runs before the statistics zone is
	// chosen, and the first renewal re-cuts them in it (TestRenew…). Nothing
	// says yet which zone they are cut in.
	_, recorded, err := PartitionZone(t.Context(), db)
	require.NoError(t, err)
	assert.False(t, recorded, "the zone is not written down by the migration")

	utc := inUTC(t, db)
	now := time.Now().UTC()
	current := monthOf(t, utc, now)
	assert.Equal(t, monthsBetween(current.Add(-1), current.Add(monthsAhead)), snap.months,
		"last month's and six past the current")

	start, err := utc.Start(t.Context(), current)
	require.NoError(t, err)
	end, err := utc.End(t.Context(), current)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		at   time.Time
		want string
	}{
		{"now", now, current.Partition()},
		{"the first instant of the month", start, current.Partition()},
		{"the last instant before the next month", end.Add(-time.Microsecond), current.Partition()},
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
	cal := sessionCalendar(t, db)
	assert.Equal(t, Layout{Exists: true}, layoutOf(t, db), "migration 150 left the table alone: it holds rows")

	rep, err := Convert(t.Context(), db, ConvertOptions{BatchSize: 3, DropLegacy: true})
	require.NoError(t, err)
	assert.Equal(t, Layout{Exists: true}, rep.Layout)
	assert.False(t, rep.AlreadyDone)
	assert.EqualValues(t, len(rows), rep.Rows)
	assert.EqualValues(t, len(rows), rep.Copied)
	assert.False(t, rep.LegacyKept)
	assert.Equal(t, cal.Zone(), rep.Zone, "the months are cut in the session's zone: the statistics zone, for the gateway")
	assert.Contains(t, rep.Months, monthOf(t, cal, rows[0]), "the oldest row's month is ready too")
	assert.Contains(t, rep.Months, monthOf(t, cal, now).Add(monthsAhead))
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
		assert.Equal(t, monthOf(t, cal, at).Partition(), partitionOf(t, db, int64(i+1)), "the row of %s", at)
	}

	// A row written now — what the gateway does from the swap on — gets the
	// next id of the same sequence and its own month.
	id := insertUsageAt(t, db, now.Format(time.RFC3339Nano))
	assert.Equal(t, int64(len(rows)+1), id)
	assert.Equal(t, monthOf(t, cal, now).Partition(), partitionOf(t, db, id))

	// The conversion's bookkeeping is closed, and the zone the months were cut
	// in is written down with them.
	var setting int64
	require.NoError(t, db.Raw("SELECT count(*) FROM system_settings WHERE key IN (?, ?)", cursorKey, doneKey).Scan(&setting).Error)
	assert.EqualValues(t, 1, setting, "the marker is set and the cursor is gone")
	zone, recorded, err := PartitionZone(t.Context(), db)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, cal.Zone(), zone)

	// What the migration builds for a fresh install — once its first renewal
	// has cut the months in the session's zone — the command builds for a
	// table that held rows.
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
	cal := sessionCalendar(t, db)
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
	assert.Equal(t, cal.Zone(), rep.Zone, "a run that resumes keeps the zone the months were cut in")
	// What the old table holds is reported on a resumed run as it is on a dry
	// run — it used to read 0 here, with seven rows still being copied from.
	assert.EqualValues(t, len(times), rep.Rows, "the old table's rows, not zero")
	assert.EqualValues(t, 0, cursorOf(t, db))
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&count).Error)
	assert.EqualValues(t, 8, count, "seven copied, one written live")
	assert.Equal(t, monthOf(t, cal, time.Now().UTC()).Partition(), partitionOf(t, db, live))

	rep, err = Convert(t.Context(), db, ConvertOptions{DropLegacy: true})
	require.NoError(t, err)
	assert.EqualValues(t, 0, rep.Copied, "nothing left to copy")
	assert.EqualValues(t, len(times), rep.Rows, "the old table's rows are still reported")
	assert.False(t, rep.LegacyKept)
	assert.Equal(t, Layout{Exists: true, Partitioned: true}, layoutOf(t, db))
	require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&count).Error)
	assert.EqualValues(t, 8, count)
	compareWithFresh(t, db)
}

// A dry run reports what is there and changes nothing.
func TestConvert_DryRunChangesNothing(t *testing.T) {
	db := plainUsageLogs(t, "2025-09-03T00:00:00Z", "2026-12-01T00:00:00Z").DB
	cal := sessionCalendar(t, db)

	rep, err := Convert(t.Context(), db, ConvertOptions{DryRun: true, DropLegacy: true})
	require.NoError(t, err)
	assert.EqualValues(t, 2, rep.Rows)
	assert.Equal(t, Layout{Exists: true}, rep.Layout)
	assert.Equal(t, "2025-09-03 00:00:00 +0000 UTC", rep.From.UTC().String())
	assert.Equal(t, "2026-12-01 00:00:00 +0000 UTC", rep.Until.UTC().String())
	assert.Equal(t, cal.Zone(), rep.Zone)
	assert.Equal(t, monthsBetween(monthOf(t, cal, rep.From), monthOf(t, cal, time.Now()).Add(monthsAhead)), rep.Months,
		"the rows' months, three past the newest, and what the renewal keeps")
	assert.Zero(t, rep.Copied)

	assert.Equal(t, Layout{Exists: true}, layoutOf(t, db))
	assert.EqualValues(t, 0, cursorOf(t, db))
	_, recorded, err := PartitionZone(t.Context(), db)
	require.NoError(t, err)
	assert.False(t, recorded, "a dry run writes nothing, the zone included")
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

// The conversion cuts the months in the session's zone — summer time
// included — and writes the zone down with them.
func TestConvert_CutsMonthsInTheStatisticsZone(t *testing.T) {
	// March 8, 2026 is when New York moves its clocks: 02:00 becomes 03:00.
	rows := []time.Time{
		time.Date(2026, time.March, 8, 6, 30, 0, 0, time.UTC), // 01:30 there, standard time
		time.Date(2026, time.March, 8, 7, 0, 0, 0, time.UTC),  // an hour later by the clock, 03:00 daylight time
		time.Date(2026, time.April, 1, 3, 30, 0, 0, time.UTC), // March 31, 23:30 there; April in UTC
	}
	times := make([]string, len(rows))
	for i, at := range rows {
		times[i] = at.Format(time.RFC3339Nano)
	}
	db := plainUsageLogs(t, times...).DB
	ny := inZone(t, db, "America/New_York")
	cal := calendarOf(ny, "America/New_York")

	rep, err := Convert(t.Context(), ny, ConvertOptions{BatchSize: 2, DropLegacy: true})
	require.NoError(t, err)
	assert.Equal(t, "America/New_York", rep.Zone)
	zone, recorded, err := PartitionZone(t.Context(), ny)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, "America/New_York", zone, "the zone was written down in the same transaction as the table")

	// All three rows are March in New York, and they went to March's partition.
	for i, at := range rows {
		assert.Equal(t, Month{Year: 2026, Month: time.March}, monthOf(t, cal, at), "%s", at)
		assert.Equal(t, "usage_logs_2026_03", partitionOf(t, ny, int64(i+1)), "the row of %s", at)
	}
	assertCutIn(t, ny, cal)
	// The month runs from midnight in standard time to midnight in daylight
	// time: an hour shorter than the calendar says.
	start, err := cal.Start(t.Context(), Month{Year: 2026, Month: time.March})
	require.NoError(t, err)
	end, err := cal.End(t.Context(), Month{Year: 2026, Month: time.March})
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, time.March, 1, 5, 0, 0, 0, time.UTC), start)
	assert.Equal(t, time.Date(2026, time.April, 1, 4, 0, 0, 0, time.UTC), end)
}

// The renewal makes last month's and six months past the current ready, and
// leaves a plain table alone.
func TestRenew(t *testing.T) {
	db := dialecttest.PG(t).DB
	cal := sessionCalendar(t, db)
	now := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)
	current := monthOf(t, cal, now)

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
	assert.Equal(t, monthsBetween(current.Add(-1), current.Add(monthsAhead)), snap.months)
	assert.Equal(t, "DEFAULT", snap.bounds[DefaultPartition], "the default partition is there too")
	assertCutIn(t, db, cal)

	// A month later: the next month is added, the ones there stay.
	require.NoError(t, Renew(t.Context(), db, now.AddDate(0, 1, 0)))
	snap = takeSnapshot(t, db)
	assert.Equal(t, monthsBetween(current.Add(-1), current.Add(monthsAhead+1)), snap.months)

	// A plain table is left alone.
	plain := plainUsageLogs(t, "2026-12-01T00:00:00Z").DB
	require.NoError(t, Renew(t.Context(), plain, now))
	assert.Equal(t, Layout{Exists: true}, layoutOf(t, plain))
	assert.Empty(t, partitionNames(t, plain))
}

// Where a month starts, and which month an instant is in, is the zone's say —
// and the database is asked, which knows summer time. A fixed offset is a
// zone too.
func TestCalendar(t *testing.T) {
	db := dialecttest.PG(t).DB
	ny := inZone(t, db, "America/New_York")
	ctx := t.Context()

	cal := calendarOf(ny, "America/New_York")
	for _, tc := range []struct {
		month      Month
		start, end time.Time
	}{
		// New York moves its clocks on March 8 and November 1, 2026.
		{Month{Year: 2026, Month: time.March}, time.Date(2026, time.March, 1, 5, 0, 0, 0, time.UTC), time.Date(2026, time.April, 1, 4, 0, 0, 0, time.UTC)},
		{Month{Year: 2026, Month: time.November}, time.Date(2026, time.November, 1, 4, 0, 0, 0, time.UTC), time.Date(2026, time.December, 1, 5, 0, 0, 0, time.UTC)},
	} {
		start, err := cal.Start(ctx, tc.month)
		require.NoError(t, err)
		end, err := cal.End(ctx, tc.month)
		require.NoError(t, err)
		assert.Equal(t, tc.start, start, "%s starts", tc.month)
		assert.Equal(t, tc.end, end, "%s ends", tc.month)
	}

	// 03:30 UTC on July 1: still June in New York, July in Shanghai.
	at := time.Date(2026, time.July, 1, 3, 30, 0, 0, time.UTC)
	assert.Equal(t, Month{Year: 2026, Month: time.June}, monthOf(t, cal, at))
	assert.Equal(t, Month{Year: 2026, Month: time.July}, monthOf(t, calendarOf(ny, "Asia/Shanghai"), at))
	// A zone of a fixed offset, which has an IANA name of its own, is one too:
	// Etc/GMT-8 is UTC+8 — those names take the POSIX sign.
	assert.Equal(t, Month{Year: 2026, Month: time.July}, monthOf(t, calendarOf(ny, "Etc/GMT-8"), at), "a fixed offset is a zone")

	// The session's calendar is the one of the zone the session runs in.
	session := sessionCalendar(t, ny)
	zone, err := SessionZone(ctx, ny)
	require.NoError(t, err)
	assert.Equal(t, zone, session.Zone())
}

// A fresh install starts with months in UTC — migration 150 runs before the
// statistics zone is chosen — and no zone written down. The first renewal in
// the statistics zone cuts them there while the table is empty, writes the
// zone down, and a row lands in the month that zone says it is.
func TestRenew_CutsAnEmptyTablesMonthsInTheStatisticsZone(t *testing.T) {
	db := dialecttest.PG(t).DB
	ny := inZone(t, db, "America/New_York")
	cal := calendarOf(ny, "America/New_York")
	_, recorded, err := PartitionZone(t.Context(), ny)
	require.NoError(t, err)
	require.False(t, recorded)

	now := time.Date(2026, time.July, 1, 3, 30, 0, 0, time.UTC) // June 30, 23:30 in New York
	current := Month{Year: 2026, Month: time.June}
	require.NoError(t, Renew(t.Context(), ny, now))

	zone, recorded, err := PartitionZone(t.Context(), ny)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, "America/New_York", zone)

	// Last month's and six past the current — June is the current one there,
	// although UTC says July — from midnight to midnight in New York.
	months, err := Months(t.Context(), ny)
	require.NoError(t, err)
	assert.Equal(t, monthsBetween(current.Add(-1), current.Add(monthsAhead)), months)
	assertCutIn(t, ny, cal)

	for _, tc := range []struct {
		at   time.Time
		want Month
	}{
		{time.Date(2026, time.July, 1, 3, 59, 59, 0, time.UTC), Month{Year: 2026, Month: time.June}}, // the last second of June there
		{time.Date(2026, time.July, 1, 4, 0, 0, 0, time.UTC), Month{Year: 2026, Month: time.July}},   // midnight
		{time.Date(2026, time.July, 1, 1, 0, 0, 0, time.UTC), Month{Year: 2026, Month: time.June}},   // 21:00 on June 30 there
	} {
		id := insertUsageAt(t, ny, tc.at.Format(time.RFC3339Nano))
		assert.Equal(t, tc.want.Partition(), partitionOf(t, ny, id), "%s", tc.at)
	}

	// From here on the zone is written down and the months line up with it:
	// the next renewal adds what the clock asks for and touches nothing else.
	before := takeSnapshot(t, ny).bounds
	require.NoError(t, Renew(t.Context(), ny, now.AddDate(0, 2, 0)))
	after := takeSnapshot(t, ny).bounds
	for name, bound := range before {
		assert.Equal(t, bound, after[name], "%s", name)
	}
	assertCutIn(t, ny, cal)
}

// The zone a table's months were cut in is written down. A session in
// another zone — the statistics zone is set once, so this is a table
// partitioned somewhere else and moved — gets the months re-cut only while
// the table is empty; once it holds rows they stay, and new months keep
// coming in the recorded zone.
func TestRenew_RecutsOnlyWhileTheTableIsEmpty(t *testing.T) {
	db := dialecttest.PG(t).DB
	now := time.Date(2026, time.July, 1, 3, 30, 0, 0, time.UTC)
	inNewYork := Month{Year: 2026, Month: time.June} // 23:30 on June 30 there
	inParis := Month{Year: 2026, Month: time.July}   // 05:30 on July 1 there

	// Cut in New York, by the first renewal there.
	ny := inZone(t, db, "America/New_York")
	require.NoError(t, Renew(t.Context(), ny, now))
	assertCutIn(t, ny, calendarOf(ny, "America/New_York"))
	months, err := Months(t.Context(), ny)
	require.NoError(t, err)
	assert.Equal(t, monthsBetween(inNewYork.Add(-1), inNewYork.Add(monthsAhead)), months)
	require.NoError(t, ny.Commit().Error)

	// Still empty, and the session now runs in Paris: cut there instead.
	paris := inZone(t, db, "Europe/Paris")
	require.NoError(t, Renew(t.Context(), paris, now))
	zone, recorded, err := PartitionZone(t.Context(), paris)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, "Europe/Paris", zone)
	assertCutIn(t, paris, calendarOf(paris, "Europe/Paris"))
	months, err = Months(t.Context(), paris)
	require.NoError(t, err)
	assert.Equal(t, monthsBetween(inParis.Add(-1), inParis.Add(monthsAhead)), months)
	require.NoError(t, paris.Commit().Error)

	// With rows in it the months stay what they are, and the zone stays what
	// it was written down as.
	insertUsageAt(t, db, "2026-06-15T10:00:00Z")
	tokyo := inZone(t, db, "Asia/Tokyo")
	// A month went missing: the renewal makes it again, in the recorded zone.
	require.NoError(t, tokyo.Exec("DROP TABLE "+quote(inParis.Add(monthsAhead).Partition())).Error)
	require.NoError(t, Renew(t.Context(), tokyo, now))
	zone, recorded, err = PartitionZone(t.Context(), tokyo)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, "Europe/Paris", zone, "not the session's")
	assertCutIn(t, tokyo, calendarOf(tokyo, "Europe/Paris"))
	months, err = Months(t.Context(), tokyo)
	require.NoError(t, err)
	assert.Equal(t, monthsBetween(inParis.Add(-1), inParis.Add(monthsAhead)), months)
	require.NoError(t, tokyo.Commit().Error)

	// In the recorded zone itself nothing is re-cut: a row keeps its partition.
	where := partitionOf(t, db, 1)
	require.NoError(t, Renew(t.Context(), inZone(t, db, "Europe/Paris"), now))
	assert.Equal(t, where, partitionOf(t, db, 1))
}

// A table partitioned before the zone was written down keeps its months: the
// earlier build cut them in UTC. If they are the session's, that is written
// down; otherwise the table is treated as what it is — cut in UTC — and
// never re-cut once it holds rows.
func TestRenew_KeepsTheMonthsOfAnEarlierLayout(t *testing.T) {
	db := dialecttest.PG(t).DB
	now := time.Now().UTC()
	utc := inUTC(t, db)
	insertUsageAt(t, db, now.Format(time.RFC3339Nano))

	// In a session that runs in UTC the months already are the session's.
	utcSession := inZone(t, db, "UTC")
	require.NoError(t, Renew(t.Context(), utcSession, now))
	zone, recorded, err := PartitionZone(t.Context(), utcSession)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, "UTC", zone)
	require.NoError(t, utcSession.Commit().Error)

	// In one that does not, they stay in UTC anyway: there are rows. The
	// months that are missing are added there, in UTC.
	shanghai := inZone(t, db, "Asia/Shanghai")
	require.NoError(t, Renew(t.Context(), shanghai, now.AddDate(1, 0, 0))) // long after the months there ran out
	assertCutIn(t, shanghai, utc)
	zone, recorded, err = PartitionZone(t.Context(), shanghai)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, "UTC", zone)
	months, err := Months(t.Context(), shanghai)
	require.NoError(t, err)
	assert.Contains(t, months, monthOf(t, utc, now.AddDate(1, 0, 0)).Add(monthsAhead), "the months that were missing were added, in UTC")
	require.NoError(t, shanghai.Commit().Error)

	// A session in UTC again, with the zone now written down: nothing to do
	// but keep the months ahead of the clock.
	require.NoError(t, Renew(t.Context(), inZone(t, db, "UTC"), now.AddDate(2, 0, 0)))
	assertCutIn(t, db, utc)
}

// --- helpers ---------------------------------------------------------------

func layoutOf(t *testing.T, db *gorm.DB) Layout {
	t.Helper()
	layout, err := Inspect(t.Context(), db)
	require.NoError(t, err)
	return layout
}

// inZone opens a transaction whose session runs in the time zone — what the
// gateway's connections look like when the statistics zone is that one. It is
// rolled back when the test ends, unless the test committed it.
func inZone(t *testing.T, db *gorm.DB, zone string) *gorm.DB {
	t.Helper()
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { _ = tx.Rollback().Error })
	require.NoError(t, tx.Exec("SET LOCAL TIME ZONE '"+strings.ReplaceAll(zone, "'", "''")+"'").Error)
	return tx
}

// inUTC is the calendar of UTC, whatever zone the test session runs in.
func inUTC(t *testing.T, db *gorm.DB) *Calendar {
	t.Helper()
	return calendarOf(db, "UTC")
}

// sessionCalendar is the calendar of the zone the session runs in.
func sessionCalendar(t *testing.T, db *gorm.DB) *Calendar {
	t.Helper()
	cal, err := CalendarOf(t.Context(), db)
	require.NoError(t, err)
	return cal
}

// monthOf is the month at falls in, by cal.
func monthOf(t *testing.T, cal *Calendar, at time.Time) Month {
	t.Helper()
	m, err := cal.Of(t.Context(), at)
	require.NoError(t, err)
	return m
}

// assertCutIn checks that every month partition of usage_logs has the bounds
// cal makes for the month in its name. The check is made in the database —
// the bounds it holds against the first instants of the month in cal's zone,
// both computed there — so that it holds whatever zone the connection was
// opened in and wherever the driver places the timestamps it reads.
func assertCutIn(t *testing.T, db *gorm.DB, cal *Calendar) {
	t.Helper()
	const months = `SELECT c.relname AS name,
			nullif(substring(pg_get_expr(c.relpartbound, c.oid) FROM 'FROM \(''([^'']+)''\)'), '')::timestamptz AS lo,
			nullif(substring(pg_get_expr(c.relpartbound, c.oid) FROM 'TO \(''([^'']+)''\)'), '')::timestamptz AS hi
		FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass('usage_logs') AND c.relname ~ '^usage_logs_[0-9]{4}_(0[1-9]|1[0-2])$'`
	var count int64
	require.NoError(t, db.WithContext(t.Context()).Raw("SELECT count(*) FROM ("+months+") m").Scan(&count).Error)
	require.NotZero(t, count, "usage_logs has month partitions")

	// The first of the month as the partition's name says it, in cal's zone.
	var stray []string
	require.NoError(t, db.WithContext(t.Context()).Raw(`WITH months AS (`+months+`)
		SELECT m.name FROM months m
		CROSS JOIN LATERAL (SELECT CAST(substring(m.name from 12 for 4) || '-' || substring(m.name from 17 for 2) || '-01' AS date) AS first) d
		WHERE m.lo IS NULL OR m.hi IS NULL
		   OR m.lo <> (d.first::timestamp AT TIME ZONE ?)
		   OR m.hi <> ((d.first + interval '1 month')::timestamp AT TIME ZONE ?)
		ORDER BY m.name`, cal.zone, cal.zone).Scan(&stray).Error)
	assert.Empty(t, stray, "month partitions not cut on the first instant of the month in %s", cal.zone)

	// And as the package reads them back.
	bounds, err := monthBounds(t.Context(), db)
	require.NoError(t, err)
	edges := make([]Month, 0, 2*len(bounds))
	for _, b := range bounds {
		edges = append(edges, b.month, b.month.Add(1))
	}
	starts, err := cal.starts(t.Context(), edges)
	require.NoError(t, err)
	for _, b := range bounds {
		assert.True(t, b.lo.Equal(starts[b.month]), "%s starts at %s, want %s", b.name, b.lo, starts[b.month])
		assert.True(t, b.hi.Equal(starts[b.month.Add(1)]), "%s ends at %s, want %s", b.name, b.hi, starts[b.month.Add(1)])
	}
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

// compareWithFresh checks a converted usage_logs against what the gateway
// has on a fresh install: the table the migration builds once its first
// renewal has cut the months in the session's zone — the statistics zone.
// Same keys, same indexes, same foreign keys, same sequence, and the same
// bounds for every month both have.
func compareWithFresh(t *testing.T, converted *gorm.DB) {
	t.Helper()
	fresh := dialecttest.PG(t).DB
	require.NoError(t, Renew(t.Context(), fresh, time.Now()))
	freshSnap := takeSnapshot(t, fresh)
	got := takeSnapshot(t, converted)
	assert.Equal(t, freshSnap.primaryKey, got.primaryKey)
	assert.Equal(t, freshSnap.uniqueIndexes, got.uniqueIndexes)
	assert.Equal(t, freshSnap.indexes, got.indexes)
	assert.Equal(t, freshSnap.foreignKeys, got.foreignKeys)
	assert.Equal(t, freshSnap.sequenceOwner, got.sequenceOwner)
	assert.Contains(t, got.bounds, DefaultPartition)
	for name, bound := range freshSnap.bounds {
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
