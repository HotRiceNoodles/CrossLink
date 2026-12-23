package model

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 000149 corrects the mcp_tool_call_logs month partitions the renewal built
// from its run date, and the ones cut in a time zone the system no longer
// runs in. These tests lay that state out on the real chain at 148, apply
// 000149, and read the result back. None of them is parallel: each takes its
// scratch database from dialecttest.PG, which moves the working directory.
//
// Partition bounds are date literals, which the server reads in the session's
// time zone — so is every literal these tests write. A handle's zone is stated
// wherever it matters: nothing in the connection string is the server's own
// zone, timezone=<zone> is what the product dials with its statistics zone.

// mcpPartition is one monthly partition of mcp_tool_call_logs and the range it
// covers.
type mcpPartition struct {
	Lo, Hi time.Time
}

// mcpPartitionsBounds lists mcp_tool_call_logs' month partitions by name, with
// their bounds. The default partition has no range and is not listed.
func mcpPartitionsBounds(t *testing.T, db *gorm.DB) map[string]mcpPartition {
	t.Helper()
	var rows []struct {
		Name string
		Lo   time.Time
		Hi   time.Time
	}
	require.NoError(t, db.Raw(`
		SELECT c.relname AS name,
		       (regexp_match(pg_get_expr(c.relpartbound, c.oid), 'FROM \(''([^'']+)''\) TO \(''([^'']+)''\)'))[1]::timestamptz AS lo,
		       (regexp_match(pg_get_expr(c.relpartbound, c.oid), 'FROM \(''([^'']+)''\) TO \(''([^'']+)''\)'))[2]::timestamptz AS hi
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = 'mcp_tool_call_logs'
		  AND c.relname <> 'mcp_tool_call_logs_default'`).Scan(&rows).Error)
	out := make(map[string]mcpPartition, len(rows))
	for _, r := range rows {
		out[r.Name] = mcpPartition{Lo: r.Lo, Hi: r.Hi}
	}
	return out
}

// mcpServerZoneDB opens the scratch database with the connection string
// pgAtVersion hands the migrator: nothing about time zones in it, so the
// session runs in the server's default zone. On a server whose default zone
// is UTC that is the commonest deployment — the container, and the statistics
// zone, both UTC.
func mcpServerZoneDB(t *testing.T, pg *dialecttest.PGDB) *gorm.DB {
	t.Helper()
	return mcpOpen(t, pg.URL())
}

// mcpZoneURL is the scratch database as a connection string that carries zone,
// the way the product's migrator and runtime pool dial it: the name is written
// as it is, not percent-encoded.
func mcpZoneURL(t *testing.T, pg *dialecttest.PGDB, zone string) string {
	t.Helper()
	sep := "?"
	if strings.Contains(pg.URL(), "?") {
		sep = "&"
	}
	return pg.URL() + sep + "timezone=" + zone
}

func mcpOpen(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// mcpZoneDB opens the scratch database in zone: what the gateway's pool is
// after the statistics time zone is that zone.
func mcpZoneDB(t *testing.T, pg *dialecttest.PGDB, zone string) *gorm.DB {
	t.Helper()
	return mcpOpen(t, mcpZoneURL(t, pg, zone))
}

// mcpMigratorInZone is the product's migrator: golang-migrate dialing a
// connection string that carries the statistics time zone. The chain is read
// relative to the working directory, so the caller has already moved it to the
// repository root.
func mcpMigratorInZone(t *testing.T, pg *dialecttest.PGDB, zone string) *migrate.Migrate {
	t.Helper()
	m, err := migrate.New("file://migrations/postgres", mcpZoneURL(t, pg, zone))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	return m
}

// mcpFirstBoot is a scratch database and the migrator of a first start whose
// statistics time zone is zone. Nothing has run yet.
func mcpFirstBoot(t *testing.T, zone string) (*dialecttest.PGDB, *migrate.Migrate) {
	t.Helper()
	pg := dialecttest.PG(t, dialecttest.NoMigrate())
	t.Chdir(filepath.Join("..", ".."))
	return pg, mcpMigratorInZone(t, pg, zone)
}

// mcpMonth is the range a whole-month partition of that month covers, computed
// by the server from the same date literals the migrations write, in the
// session's zone.
func mcpMonth(t *testing.T, db *gorm.DB, year int, month time.Month) mcpPartition {
	t.Helper()
	first := fmt.Sprintf("%04d-%02d-01", year, int(month))
	var p mcpPartition
	require.NoError(t, db.Raw(
		"SELECT ('"+first+"'::date)::timestamptz, ('"+first+"'::date + interval '1 month')::date::timestamptz").Row().Scan(&p.Lo, &p.Hi))
	return p
}

// mcpMisaligned creates month partitions the way the renewal built them from
// 2026-10-19 on: from a run date, one calendar month long, named by the month
// the run date falls in. The literals are read in db's zone.
func mcpMisaligned(t *testing.T, db *gorm.DB, runDates ...time.Time) {
	t.Helper()
	for _, d := range runDates {
		name := d.Format("2006_01")
		sql := fmt.Sprintf("CREATE TABLE mcp_tool_call_logs_%s PARTITION OF mcp_tool_call_logs FOR VALUES FROM ('%s') TO ('%s')",
			name, d.Format("2006-01-02"), d.AddDate(0, 1, 0).Format("2006-01-02"))
		require.NoError(t, db.Exec(sql).Error, sql)
	}
}

func mcpInsert(t *testing.T, db *gorm.DB, requestID, createdAt string) {
	t.Helper()
	require.NoError(t, db.Exec(
		"INSERT INTO mcp_tool_call_logs (request_id, status, created_at) VALUES (?, 1, ?::timestamptz)", requestID, createdAt).Error)
}

// mcpRowsAt is where each listed request's row is stored, by partition name.
func mcpRowsAt(t *testing.T, db *gorm.DB, requestIDs ...string) map[string]string {
	t.Helper()
	var rows []struct {
		RequestID string
		Partition string
	}
	require.NoError(t, db.Raw(
		"SELECT request_id, tableoid::regclass::text AS partition FROM mcp_tool_call_logs WHERE request_id IN ? ORDER BY request_id",
		requestIDs).Scan(&rows).Error)
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.RequestID] = r.Partition
	}
	return out
}

func mcpChildren(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(
		"SELECT COUNT(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhparent WHERE c.relname = 'mcp_tool_call_logs'").Scan(&n).Error)
	return n
}

func mcpMonthName(year int, month time.Month) string {
	return fmt.Sprintf("mcp_tool_call_logs_%04d_%02d", year, int(month))
}

const mcpPartitionsUp = "migrations/postgres/000149_mcp_tool_call_logs_month_partitions.up.sql"

// On a table whose partitions are all whole months the migration changes
// nothing, and running its body a second time changes nothing either.
func TestMcpPartitionsMigration_NothingToCorrect(t *testing.T) {
	pg, m := pgAtVersion(t, 148)
	db := mcpServerZoneDB(t, pg)

	before := mcpPartitionsBounds(t, db)
	require.Len(t, before, 12, "the twelve months of 2026 that migration 000039 created")
	require.NoError(t, m.Migrate(149), "000149 up must apply")
	assert.Equal(t, before, mcpPartitionsBounds(t, db))
	assert.EqualValues(t, 13, mcpChildren(t, db), "twelve months and the default partition")

	sql, err := os.ReadFile(filepath.Join(mcpPartitionsUp))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
	assert.Equal(t, before, mcpPartitionsBounds(t, db), "applying the body again is a no-op")

	require.NoError(t, m.Steps(-1), "000149 down must apply cleanly")
}

// The partitions the renewal built from its run date are rebuilt as whole
// months, and nothing else is added for empty ones. Afterwards the corrected
// renewal extends the horizon without hitting an overlap.
func TestMcpPartitionsMigration_RebuildsEmptyOnesAsWholeMonths(t *testing.T) {
	pg, m := pgAtVersion(t, 148)
	db := mcpServerZoneDB(t, pg)

	// A first start on the 19th, a later one on the 5th.
	mcpMisaligned(t, db,
		time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.February, 19, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.March, 19, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.May, 5, 0, 0, 0, 0, time.UTC))

	require.NoError(t, m.Migrate(149), "000149 up must apply")

	after := mcpPartitionsBounds(t, db)
	for _, month := range []time.Month{time.January, time.February, time.March, time.May} {
		name := mcpMonthName(2027, month)
		assert.Equal(t, mcpMonth(t, db, 2027, month), after[name], name)
	}
	assert.NotContains(t, after, mcpMonthName(2027, time.April), "April was never misaligned and nothing needs it")
	assert.NotContains(t, after, mcpMonthName(2027, time.June), "an empty partition's rows cannot reach the next month")
	assert.EqualValues(t, 17, mcpChildren(t, db), "twelve months, four rebuilt, and the default partition")

	require.NoError(t, pg.Dia.EnsureMonthlyPartitions(context.Background(), db, "mcp_tool_call_logs", 6),
		"the corrected renewal must get past the partitions that used to overlap its months")

	require.NoError(t, m.Steps(-1), "000149 down must apply cleanly")
}

// A deployment that upgrades after 2027-01-01 has rows inside the misaligned
// partitions and in the default partition (the month's first days). Every row
// ends up in the partition of its own month; rows outside the corrected months
// are not touched.
func TestMcpPartitionsMigration_MovesRowsToTheirMonth(t *testing.T) {
	pg, m := pgAtVersion(t, 148)
	db := mcpServerZoneDB(t, pg)

	mcpMisaligned(t, db,
		time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.February, 19, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.May, 5, 0, 0, 0, 0, time.UTC))
	rows := map[string]string{ // request id -> created_at
		"r-1220": "2026-12-20 10:00:00+00",
		"r-0105": "2027-01-05 10:00:00+00",
		"r-0125": "2027-01-25 10:00:00+00",
		"r-0210": "2027-02-10 10:00:00+00",
		"r-0225": "2027-02-25 10:00:00+00",
		"r-0305": "2027-03-05 10:00:00+00",
		"r-0520": "2027-05-20 10:00:00+00",
		"r-0801": "2027-08-01 10:00:00+00",
	}
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	for _, id := range ids {
		mcpInsert(t, db, id, rows[id])
	}
	// Where the misaligned layout puts them: February 10 in the partition
	// named January, March 5 in the one named February, and the first days of
	// January in the default partition.
	before := mcpRowsAt(t, db, ids...)
	assert.Equal(t, mcpMonthName(2027, time.January), before["r-0210"])
	assert.Equal(t, mcpMonthName(2027, time.February), before["r-0305"])
	assert.Equal(t, "mcp_tool_call_logs_default", before["r-0105"])

	require.NoError(t, m.Migrate(149), "000149 up must apply")

	after := mcpRowsAt(t, db, ids...)
	want := map[string]string{
		"r-1220": mcpMonthName(2026, time.December),
		"r-0105": mcpMonthName(2027, time.January),
		"r-0125": mcpMonthName(2027, time.January),
		"r-0210": mcpMonthName(2027, time.February),
		"r-0225": mcpMonthName(2027, time.February),
		"r-0305": mcpMonthName(2027, time.March), // March exists because a row reached into it
		"r-0520": mcpMonthName(2027, time.May),
		"r-0801": "mcp_tool_call_logs_default", // outside the corrected months
	}
	assert.Equal(t, want, after)

	bounds := mcpPartitionsBounds(t, db)
	assert.Equal(t, mcpMonth(t, db, 2027, time.March), bounds[mcpMonthName(2027, time.March)])
	assert.NotContains(t, bounds, mcpMonthName(2027, time.June), "May's row stays in May")
	var leftovers int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM pg_class WHERE relname LIKE 'mcp_tool_call_logs_%misaligned%'").Scan(&leftovers).Error)
	assert.Zero(t, leftovers, "the detached tables are gone once their rows are back")

	require.NoError(t, m.Steps(-1), "000149 down must apply cleanly")
}

// In a rolling upgrade an instance still on the old build can start after
// 000149 has run and renew the months beyond the corrected ones from its run
// date again. The migration body can then be run by hand, once every instance
// is on the new build: it is a no-op where all is well, and corrects what the
// old build added in the meantime.
func TestMcpPartitionsMigration_RunnableAgainAfterAnOldBuildRenews(t *testing.T) {
	pg, m := pgAtVersion(t, 148)
	db := mcpServerZoneDB(t, pg)
	sql, err := os.ReadFile(filepath.Join(mcpPartitionsUp))
	require.NoError(t, err)

	mcpMisaligned(t, db, time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC))
	require.NoError(t, m.Migrate(149), "000149 up must apply")
	bounds := mcpPartitionsBounds(t, db)
	require.NoError(t, db.Exec(string(sql)).Error, "run by hand right after the upgrade")
	assert.Equal(t, bounds, mcpPartitionsBounds(t, db), "nothing left to correct, nothing changed")

	// In July an instance on the old build starts on the 5th and renews.
	mcpMisaligned(t, db,
		time.Date(2027, time.July, 5, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.August, 5, 0, 0, 0, 0, time.UTC))
	mcpInsert(t, db, "r-0701", "2027-07-01 10:00:00+00") // the month's first days: the default partition
	mcpInsert(t, db, "r-0801", "2027-08-01 10:00:00+00") // August the 1st: the partition named July
	before := mcpRowsAt(t, db, "r-0701", "r-0801")
	assert.Equal(t, "mcp_tool_call_logs_default", before["r-0701"])
	assert.Equal(t, mcpMonthName(2027, time.July), before["r-0801"])

	require.NoError(t, db.Exec(string(sql)).Error, "run by hand once every instance is on the new build")

	assert.Equal(t, map[string]string{
		"r-0701": mcpMonthName(2027, time.July),
		"r-0801": mcpMonthName(2027, time.August),
	}, mcpRowsAt(t, db, "r-0701", "r-0801"))
	bounds = mcpPartitionsBounds(t, db)
	assert.Equal(t, mcpMonth(t, db, 2027, time.July), bounds[mcpMonthName(2027, time.July)])
	assert.Equal(t, mcpMonth(t, db, 2027, time.August), bounds[mcpMonthName(2027, time.August)])
}

// A partition whose bounds are neither a month nor the renewal's shape — a
// ten-day range, and half of one — is not judged and not touched; the one the
// renewal built is still corrected.
func TestMcpPartitionsMigration_LeavesWhatItCannotJudge(t *testing.T) {
	pg, m := pgAtVersion(t, 148)
	db := mcpServerZoneDB(t, pg)

	mcpMisaligned(t, db, time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC))
	require.NoError(t, db.Exec(`CREATE TABLE mcp_tool_call_logs_2027_08 PARTITION OF mcp_tool_call_logs
		FOR VALUES FROM ('2027-08-05 10:00:00+00') TO ('2027-08-15 10:00:00+00')`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE mcp_tool_call_logs_2027_09 PARTITION OF mcp_tool_call_logs
		FOR VALUES FROM ('2027-09-05 00:00:00+00') TO ('2027-09-20 00:00:00+00')`).Error)
	before := mcpPartitionsBounds(t, db)

	require.NoError(t, m.Migrate(149), "000149 up must apply")

	bounds := mcpPartitionsBounds(t, db)
	assert.Equal(t, before[mcpMonthName(2027, time.August)], bounds[mcpMonthName(2027, time.August)], "left exactly as it was")
	assert.Equal(t, before[mcpMonthName(2027, time.September)], bounds[mcpMonthName(2027, time.September)], "left exactly as it was")
	assert.Equal(t, mcpMonth(t, db, 2027, time.January), bounds[mcpMonthName(2027, time.January)])

	require.NoError(t, m.Steps(-1), "000149 down must apply cleanly")
}

// The migrator's connection carries the statistics time zone, as the gateway's
// does. Where that is not the server's zone the twelve months are cut there,
// 000149 rebuilds the renewal's partitions there too, and the twelve are left
// alone.
func TestMcpPartitionsMigration_RebuildsInTheMigratorsZone(t *testing.T) {
	const zone = "Asia/Shanghai"
	pg, m := mcpFirstBoot(t, zone)
	gw := mcpZoneDB(t, pg, zone)
	require.NoError(t, m.Migrate(148), "the chain to 148, the twelve months cut in +08")

	twelve := mcpPartitionsBounds(t, gw)
	require.Len(t, twelve, 12)
	// A renewal on October 19, in the gateway's zone.
	mcpMisaligned(t, gw,
		time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC),
		time.Date(2027, time.October, 19, 0, 0, 0, 0, time.UTC))
	mcpInsert(t, gw, "r-1025", "2027-10-25 10:00:00+08")

	require.NoError(t, m.Migrate(149), "000149 up must apply")

	bounds := mcpPartitionsBounds(t, gw)
	for name, b := range twelve {
		assert.Equal(t, b, bounds[name], "%s is a whole month here already", name)
	}
	for _, month := range []time.Month{time.January, time.October} {
		assert.Equal(t, mcpMonth(t, gw, 2027, month), bounds[mcpMonthName(2027, month)], month.String())
	}
	assert.Equal(t, mcpMonthName(2027, time.October), mcpRowsAt(t, gw, "r-1025")["r-1025"])

	require.NoError(t, m.Steps(-1), "000149 down must apply cleanly")
}

// The statistics time zone is not always the one the twelve months were cut
// in. A fresh install runs its migrations before the wizard asks for the zone
// (a container in UTC, Asia/Shanghai picked there); an operator can change it
// later. The table is then cut two ways: the twelve are whole months of the
// old zone, the renewal's partitions are cut in the new one, and a whole new
// month overlaps the old one before it. 000149 rebuilds the whole table in the
// zone the system runs in now — the twelve included, their rows following the
// new month boundaries — and the renewal carries on from there.
func TestMcpPartitionsMigration_NormalizesAMixedZoneTable(t *testing.T) {
	cases := []struct {
		first, now string
		moved      []string // rows that change partition because a boundary moved
	}{
		// The old zone is behind the new one: eight hours of each old month
		// belong to the next month now.
		{first: "UTC", now: "Asia/Shanghai", moved: []string{"r-1130", "r-1231", "r-0101"}},
		// The old zone is ahead, and on daylight saving time: March's bounds are
		// an hour apart there, which must not make it unreadable.
		{first: "America/New_York", now: "UTC", moved: []string{"r-0101"}},
	}
	for _, tc := range cases {
		t.Run(tc.first+"->"+tc.now, func(t *testing.T) {
			pg, m := mcpFirstBoot(t, tc.first)
			require.NoError(t, m.Migrate(148), "the chain to 148, the twelve months cut in the first zone")

			// The gateway, in the zone picked since: the renewal of a process
			// started on the 19th, and its rows.
			gw := mcpZoneDB(t, pg, tc.now)
			mcpMisaligned(t, gw,
				time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC),
				time.Date(2027, time.February, 19, 0, 0, 0, 0, time.UTC),
				time.Date(2027, time.March, 19, 0, 0, 0, 0, time.UTC))
			rows := map[string]string{ // request id -> created_at
				"r-1020": "2026-10-20 10:00:00+00",
				"r-1130": "2026-11-30 20:00:00+00", // December already in +08
				"r-1231": "2026-12-31 17:00:00+00", // January already in +08
				"r-0101": "2027-01-01 03:00:00+00", // still December in New York
				"r-0310": "2027-03-10 10:00:00+00",
				"r-0410": "2027-04-10 10:00:00+00",
				"r-0801": "2027-08-01 10:00:00+00",
			}
			ids := make([]string, 0, len(rows))
			for id := range rows {
				ids = append(ids, id)
				mcpInsert(t, gw, id, rows[id])
			}
			before := mcpRowsAt(t, gw, ids...)

			m2 := mcpMigratorInZone(t, pg, tc.now)
			require.NoError(t, m2.Migrate(149), "000149 up must apply")

			// Each row sits in the partition of its month in the zone the
			// system runs in now; months nothing needs have no partition.
			loc, err := time.LoadLocation(tc.now)
			require.NoError(t, err)
			want := make(map[string]string, len(rows))
			for id, at := range rows {
				ts, err := time.Parse("2006-01-02 15:04:05-07", at)
				require.NoError(t, err)
				local := ts.In(loc)
				month := local.Month()
				if local.Year() == 2026 || (local.Year() == 2027 && month <= time.April) {
					want[id] = mcpMonthName(local.Year(), month)
				} else {
					want[id] = "mcp_tool_call_logs_default"
				}
			}
			after := mcpRowsAt(t, gw, ids...)
			assert.Equal(t, want, after)
			for _, id := range tc.moved {
				assert.NotEqual(t, before[id], after[id], "%s changes partition", id)
			}

			bounds := mcpPartitionsBounds(t, gw)
			months := 0
			for month := time.Month(1); month <= 12; month++ {
				assert.Equal(t, mcpMonth(t, gw, 2026, month), bounds[mcpMonthName(2026, month)], "2026 %s", month)
				months++
			}
			for month := time.Month(1); month <= time.April; month++ {
				assert.Equal(t, mcpMonth(t, gw, 2027, month), bounds[mcpMonthName(2027, month)], "2027 %s", month)
				months++
			}
			assert.NotContains(t, bounds, mcpMonthName(2027, time.May), "no row reaches May")
			assert.EqualValues(t, months+1, mcpChildren(t, gw), "the rebuilt months and the default partition")

			// And the renewal goes on from there without an overlap.
			dia := dialect.NewPostgresDialect(dialect.DBConfig{Driver: "postgres", Timezone: tc.now})
			require.NoError(t, dia.EnsureMonthlyPartitions(context.Background(), gw, "mcp_tool_call_logs", 6))
		})
	}
}

// When the correction cannot be finished — here a partition of a shape the
// migration cannot judge sits inside the month it is about to rebuild — all of
// it rolls back: the migration still succeeds, so the upgrade is not blocked,
// and the table is exactly as it was.
func TestMcpPartitionsMigration_RollsBackWhenItCannotFinish(t *testing.T) {
	pg, m := pgAtVersion(t, 148)
	db := mcpServerZoneDB(t, pg)

	// In the gap the misaligned January leaves open: it does not overlap that
	// partition, so it can be created, but it does overlap the whole month.
	require.NoError(t, db.Exec(`CREATE TABLE mcp_tool_call_logs_2027_02 PARTITION OF mcp_tool_call_logs
		FOR VALUES FROM ('2027-01-05 10:00:00+00') TO ('2027-01-15 10:00:00+00')`).Error)
	mcpMisaligned(t, db, time.Date(2027, time.January, 19, 0, 0, 0, 0, time.UTC))
	mcpInsert(t, db, "r-0125", "2027-01-25 10:00:00+00")
	before := mcpPartitionsBounds(t, db)

	require.NoError(t, m.Migrate(149), "000149 up must apply even when it cannot correct anything")

	assert.Equal(t, before, mcpPartitionsBounds(t, db), "nothing dropped, rebuilt or renamed")
	assert.EqualValues(t, 15, mcpChildren(t, db), "twelve months, the two odd ones, and the default partition")
	var leftovers int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM pg_class WHERE relname LIKE 'mcp_tool_call_logs_%misaligned%'").Scan(&leftovers).Error)
	assert.Zero(t, leftovers)
	assert.Equal(t, mcpMonthName(2027, time.January), mcpRowsAt(t, db, "r-0125")["r-0125"])
	var version int
	require.NoError(t, db.Raw("SELECT version FROM schema_migrations").Row().Scan(&version))
	assert.Equal(t, 149, version)
}
