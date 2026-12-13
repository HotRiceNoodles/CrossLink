package admin

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A fresh install reads the statistics timezone before the migrations have
// created system_settings, and again before the setup wizard has written a
// row. Both are the "nothing configured yet" answer and must not show up as
// failed queries on every first start.
func TestLoadStatsTimezone_FreshInstallStaysQuiet(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.New(log.New(&logged, "", 0), logger.Config{LogLevel: logger.Warn, SlowThreshold: time.Minute}),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	assertEmpty := func(step string) {
		t.Helper()
		if got := LoadStatsTimezone(db); got != "" {
			t.Fatalf("%s: timezone = %q, want empty", step, got)
		}
		if logged.Len() != 0 {
			t.Fatalf("%s: an absent setting was logged as an error:\n%s", step, logged.String())
		}
	}
	assertEmpty("before the table exists")
	if err := db.AutoMigrate(&model.SystemSetting{}); err != nil {
		t.Fatalf("migrate system_settings: %v", err)
	}
	assertEmpty("before the wizard wrote a row")

	if err := db.Create(&model.SystemSetting{Key: "stats_timezone", Value: "Asia/Shanghai"}).Error; err != nil {
		t.Fatalf("seed timezone: %v", err)
	}
	if got := LoadStatsTimezone(db); got != "Asia/Shanghai" {
		t.Fatalf("timezone = %q, want the configured one", got)
	}
}

// With nothing configured the days are cut in the process's own zone — the
// zone the date filters use — not in whatever zone the database session runs.
func TestDayBucketExpr_DefaultFollowsTheProcessZone(t *testing.T) {
	defer SetStatsTimezone("")
	SetStatsTimezone("") // reset any state from earlier tests

	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)

	// A zone known by name goes by its name.
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("no zoneinfo: %v", err)
	}
	if got := dayBucketExprIn("postgres", "created_at", shanghai, now); got != "DATE(created_at AT TIME ZONE 'Asia/Shanghai')" {
		t.Fatalf("named zone: got %q", got)
	}
	// An unnamed one — what Go reports for a system zone on Windows, and on
	// Linux while TZ is unset — by its offset, in its natural sign: the
	// expression is evaluated by TestDayBucketExpr_Postgres, which is where
	// the spelling is decided.
	unnamed := time.FixedZone("", 8*3600)
	if got := dayBucketExprIn("postgres", "created_at", unnamed, now); got != "DATE((created_at AT TIME ZONE 'UTC') + INTERVAL '28800 second')" {
		t.Fatalf("unnamed +08:00: got %q", got)
	}
	if got := dayBucketExprIn("postgres", "u.created_at", time.FixedZone("Local", -5*3600-1800), now); got != "DATE((u.created_at AT TIME ZONE 'UTC') + INTERVAL '-19800 second')" {
		t.Fatalf("unnamed -05:30: got %q", got)
	}
	if got := dayBucketExprIn("sqlite", "created_at", unnamed, now); got != "DATE(created_at)" {
		t.Fatalf("non-postgres bucket expr = %q, want plain DATE()", got)
	}
	// Whatever this machine's zone is, the default spells that one.
	got := dayBucketExpr("postgres", "created_at")
	if name := statsZoneName(time.Local); name != "" {
		if got != "DATE(created_at AT TIME ZONE '"+name+"')" {
			t.Fatalf("default = %q, want the process zone %q by name", got, name)
		}
	} else if !strings.HasPrefix(got, "DATE((created_at AT TIME ZONE 'UTC') + INTERVAL '") || !strings.HasSuffix(got, " second')") {
		t.Fatalf("default = %q, want the process zone's offset", got)
	}
}

func TestStatsZoneName(t *testing.T) {
	defer SetStatsTimezone("")

	// The configured zone wins over the process's.
	SetStatsTimezone("Asia/Shanghai")
	if got := statsZoneName(time.UTC); got != "Asia/Shanghai" {
		t.Fatalf("configured zone: got %q", got)
	}
	SetStatsTimezone("")
	if got := statsZoneName(time.FixedZone("CST", 8*3600)); got != "CST" {
		t.Fatalf("process zone by name: got %q", got)
	}
	// An unnamed zone, and Go's placeholder name for a system zone with no
	// name to read, are "no name".
	if got := statsZoneName(time.FixedZone("", 8*3600)); got != "" {
		t.Fatalf("unnamed zone: got %q, want none", got)
	}
	if got := statsZoneName(time.FixedZone("Local", 0)); got != "" {
		t.Fatalf("Local: got %q, want none", got)
	}
	// A name is spelled inside quotes: one that could close them is refused.
	statsTZName = "x'); DROP TABLE t; --"
	if got := statsZoneName(time.UTC); got != "" {
		t.Fatalf("unquotable name: got %q, want none", got)
	}
}

// The bucket expression must yield the statistics zone's calendar day for an
// instant, whatever zone the database session runs in. AT TIME ZONE '+08:00'
// would fail this: PostgreSQL reads a bare offset POSIX-style, with the sign
// inverted.
func TestDayBucketExpr_Postgres(t *testing.T) {
	defer SetStatsTimezone("")
	pg := dialecttest.PG(t, dialecttest.NoMigrate())

	instants := []time.Time{
		time.Date(2026, 12, 13, 6, 48, 0, 0, time.UTC),  // 14:48 at UTC+8, 01:48 at UTC-5
		time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC),  // already 12-13 at UTC+8, still 12-12 at UTC-5
		time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC), // 23:30 at UTC+8
		time.Date(2026, 12, 12, 16, 30, 0, 0, time.UTC), // 00:30 on 12-13 at UTC+8
	}
	zones := map[string]*time.Location{
		"unnamed +08:00": time.FixedZone("", 8*3600),
		"unnamed -05:00": time.FixedZone("", -5*3600),
	}
	for _, name := range []string{"Asia/Shanghai", "America/New_York"} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Skipf("no zoneinfo: %v", err)
		}
		zones[name] = loc
	}
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)

	for label, zone := range zones {
		// A named zone goes through the configuration, an unnamed one through the process zone.
		SetStatsTimezone("")
		local := zone
		if zone.String() != "" && zone.String() != "Local" {
			SetStatsTimezone(zone.String())
			local = time.UTC
		}
		expr := dayBucketExprIn("postgres", "created_at", local, now)

		for _, sessionZone := range []string{"UTC", "America/Los_Angeles"} {
			var rows []struct {
				Ord int
				D   time.Time
			}
			err := pg.DB.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SELECT set_config('timezone', ?, true)", sessionZone).Error; err != nil {
					return err
				}
				return tx.Raw(`SELECT ` + expr + ` AS d, v.ord FROM (VALUES
					(timestamptz '2026-12-13 06:48:00+00', 1), (timestamptz '2026-12-12 17:00:00+00', 2),
					(timestamptz '2026-12-12 15:30:00+00', 3), (timestamptz '2026-12-12 16:30:00+00', 4)) AS v(created_at, ord)
					ORDER BY v.ord`).Scan(&rows).Error
			})
			if err != nil {
				t.Fatalf("%s, session %s: %v", label, sessionZone, err)
			}
			if len(rows) != len(instants) {
				t.Fatalf("%s, session %s: %d rows, want %d", label, sessionZone, len(rows), len(instants))
			}
			for i, row := range rows {
				want := instants[i].In(zone).Format("2006-01-02")
				if got := row.D.Format("2006-01-02"); got != want {
					t.Fatalf("%s, session %s: instant %s buckets as %s, want %s (%s)", label, sessionZone,
						instants[i].Format(time.RFC3339), got, want, instants[i].In(zone).Format(time.RFC3339))
				}
			}
		}
	}
}

func TestDayBucketExpr_OtherDialectIsPlainDate(t *testing.T) {
	defer SetStatsTimezone("")
	SetStatsTimezone("Asia/Shanghai")
	if got := dayBucketExpr("sqlite", "created_at"); got != "DATE(created_at)" {
		t.Fatalf("non-postgres bucket expr = %q, want plain DATE()", got)
	}
}

func TestSetStatsTimezone_InvalidFallsBackToLocal(t *testing.T) {
	defer SetStatsTimezone("")
	SetStatsTimezone("") // reset any state from earlier tests
	SetStatsTimezone("Not/ARealZone")
	if statsTZName != "" || statsLoc != time.Local {
		t.Fatalf("invalid zone should keep local defaults, got tz=%q", statsTZName)
	}
}

// TestLocalMidnight_UsesStatsTimezone: 17:00 UTC is already the next calendar
// day in Asia/Shanghai — the day boundary must follow the stats timezone, not
// the process zone.
func TestLocalMidnight_UsesStatsTimezone(t *testing.T) {
	defer SetStatsTimezone("")
	SetStatsTimezone("Asia/Shanghai")

	utc := time.Date(2026, 9, 19, 17, 0, 0, 0, time.UTC) // Beijing 2026-09-20 01:00
	got := localMidnight(utc)
	want := time.Date(2026, 9, 20, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if !got.Equal(want) {
		t.Fatalf("localMidnight(UTC %s) = %s, want %s (Beijing midnight 09-20)", utc, got, want)
	}
}
