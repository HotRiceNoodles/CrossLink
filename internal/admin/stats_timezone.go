package admin

import (
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"gorm.io/gorm"
)

// Statistics timezone: the single timezone that defines "a day" for usage
// statistics (dashboard daily trend, PAT summaries). It must match the
// timezone used by SQL date bucketing — with a session timezone set on the
// connection (DBConfig.Timezone) and dayBucketExpr below, both sides agree.
//
// Default: server process local time (previous behavior).

var (
	statsTZName string
	statsLoc    = time.Local
)

// LoadStatsTimezone returns the system_settings stats_timezone row written
// by the setup wizard. Empty when absent, unreadable (fresh install before
// migrations), or not a valid IANA name — callers fall back to the config
// value / process local zone. DB row wins over database.timezone (P2
// direction: operational config lives in the DB, yaml is the bootstrap
// default).
func LoadStatsTimezone(db *gorm.DB) string {
	// A fresh install gets here before the migrations have created the table,
	// and until the setup wizard writes one there is no row. Both are the
	// "absent" case, not failed queries worth an error line — which is why the
	// row is read with Find: First reports a missing row as an error.
	if !db.Migrator().HasTable(&model.SystemSetting{}) {
		return ""
	}
	var rows []model.SystemSetting
	if err := db.Where("system_settings.key = ?", "stats_timezone").Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 || rows[0].Value == "" {
		return ""
	}
	if _, err := time.LoadLocation(rows[0].Value); err != nil {
		return ""
	}
	return rows[0].Value
}

// SetStatsTimezone pins the statistics timezone (IANA name, e.g.
// "Asia/Shanghai"). Empty resets to the process local timezone. Invalid
// names fall back to local with a warning. Calendar-date filters in the
// repository (audit log start_date / end_date) follow the same zone, and so
// do budget periods: a day, week or month of a budget limit is the same one
// the statistics count.
func SetStatsTimezone(name string) {
	if name == "" {
		statsTZName = ""
		statsLoc = time.Local
		repository.SetStatsLocation(nil)
		service.SetStatsLocation(time.Local)
		return
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		slog.Warn("admin: invalid stats timezone, falling back to process local", "timezone", name, "error", err)
		return
	}
	statsTZName = name
	statsLoc = loc
	repository.SetStatsLocation(loc)
	service.SetStatsLocation(loc)
}

// A zone as spelled inside AT TIME ZONE '…': an IANA name, such as
// Asia/Shanghai or Etc/GMT+8. Nothing that could close the quote fits.
var tzNameSanitizer = regexp.MustCompile(`^[A-Za-z0-9_+\-/:]+$`)

// dayBucketExpr returns a SQL expression that truncates a timestamp column to
// a calendar date in the statistics timezone instead of the DB session
// default — so early-morning requests land in the user's "today" bucket even
// when the database session runs in UTC.
//
//	postgres, zone known by name:   DATE(created_at AT TIME ZONE 'Asia/Shanghai')  (timestamptz → wall clock)
//	postgres, zone without a name:  DATE((created_at AT TIME ZONE 'UTC') + INTERVAL '28800 second')
//	others:                         DATE(created_at)                                (plain date)
//
// With no timezone configured the days follow the process's own zone, the
// one the date filters are cut in (statsLoc): plain DATE(column) cut them in
// the database session's zone instead, and a trend could start a day away
// from the range it was asked for.
func dayBucketExpr(dialectName, column string) string {
	return dayBucketExprIn(dialectName, column, time.Local, time.Now())
}

func dayBucketExprIn(dialectName, column string, local *time.Location, now time.Time) string {
	if dialectName != "postgres" {
		return "DATE(" + column + ")"
	}
	if name := statsZoneName(local); name != "" {
		return fmt.Sprintf("DATE(%s AT TIME ZONE '%s')", column, name)
	}
	// An unnamed zone is applied as its offset from UTC, taken at now — on a
	// zone with daylight saving, dates from the other half of the year are
	// then an hour off. The offset is spelled as arithmetic, not as
	// AT TIME ZONE '+08:00': PostgreSQL reads a bare offset POSIX-style,
	// where the sign is inverted ('+08:00' is UTC-8).
	_, offset := now.In(local).Zone()
	return fmt.Sprintf("DATE((%s AT TIME ZONE 'UTC') + INTERVAL '%d second')", column, offset)
}

// statsZoneName is the name dayBucketExprIn knows the statistics zone by: the
// configured one, else the process's. Empty when that zone has no name — Go
// leaves a system zone unnamed when there is no zone name to read, and the
// database rejects "Local".
func statsZoneName(local *time.Location) string {
	name := statsTZName
	if name == "" {
		name = local.String()
	}
	if name == "" || name == "Local" || !tzNameSanitizer.MatchString(name) {
		return ""
	}
	return name
}
