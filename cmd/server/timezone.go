package main

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/crosslink/internal/admin"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
)

// readStatsTimezoneOverride opens a short-lived preliminary DB pool (without
// a DSN timezone — the override lives inside the DB, so it cannot ride in
// the DSN yet) and reads the setup-wizard stats_timezone row. Callers treat
// any error as "no override" and fall back to the config value.
func readStatsTimezoneOverride(cfg *config.Config) (string, error) {
	dia, err := dialect.New(dialect.DBConfig{
		Driver:          cfg.Database.Driver,
		Host:            cfg.Database.Host,
		Port:            cfg.Database.Port,
		User:            cfg.Database.User,
		Password:        cfg.Database.Password,
		DBName:          cfg.Database.DBName,
		SSLMode:         cfg.Database.SSLMode,
		Timezone:        "",
		MaxOpenConns:    cfg.Database.MaxOpenConns,
		MaxIdleConns:    cfg.Database.MaxIdleConns,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
		ConnMaxIdleTime: cfg.Database.ConnMaxIdleTime,
	})
	if err != nil {
		return "", err
	}
	db, err := dia.InitDB()
	if err != nil {
		return "", err
	}
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	}()
	return admin.LoadStatsTimezone(db), nil
}

// resolveEffectiveTimezone applies the precedence: setup-wizard DB row >
// database.timezone config > process local zone. When the process zone has no
// IANA name (Go's "Local" placeholder on Windows / minimal containers), fall
// back to its current whole-hour UTC offset as an IANA Etc/GMT zone (e.g.
// "Etc/GMT-8" for +08:00, "Etc/GMT+5" for -05:00) so the PostgreSQL session
// still matches statsLocation() and dayBucketExpr instead of drifting onto the
// database server's default zone. Using a real IANA name also satisfies
// gorm.io/driver/postgres's OptionAfterConnect (which runs time.LoadLocation
// on the DSN timezone parameter and rejects bare POSIX specs like "UTC-8").
func resolveEffectiveTimezone(dbRow, cfgValue string) string {
	return resolveEffectiveTimezoneAt(dbRow, cfgValue, time.Local, time.Now())
}

// effectiveStatsTimezone is the statistics time zone of the deployment cfg
// describes, found the way the server finds it when it starts: the wizard's
// row, else database.timezone, else the process zone. A tool that works on
// the database outside the server opens its connections in it too: the
// conversion of usage_logs cuts its months in that zone, not in whatever
// zone the database server happens to default to.
func effectiveStatsTimezone(cfg *config.Config) string {
	dbRow := ""
	if tz, err := readStatsTimezoneOverride(cfg); err != nil {
		slog.Warn("failed to read stats_timezone override, using config timezone", "error", err)
	} else {
		dbRow = tz
	}
	return resolveEffectiveTimezone(dbRow, cfg.Database.Timezone)
}

func resolveEffectiveTimezoneAt(dbRow, cfgValue string, local *time.Location, now time.Time) string {
	if dbRow != "" && dbRow != "Local" {
		if _, err := time.LoadLocation(dbRow); err == nil {
			return dbRow
		}
	}
	if cfgValue != "" && cfgValue != "Local" {
		return cfgValue
	}
	if local != nil {
		if name := local.String(); name != "" && name != "Local" {
			return name
		}
		return pgFixedOffsetZone(local, now)
	}
	return ""
}

// pgFixedOffsetZone maps loc's whole-hour UTC offset at now to an IANA
// Etc/GMT zone (POSIX sign-inverted: "Etc/GMT-8" for +08:00, "Etc/GMT+5" for
// -05:00, "UTC" for 0). Sub-hour offsets (e.g. +05:30) have no matching
// Etc/GMT IANA name, so return "" rather than a value GORM / LoadLocation
// would reject.
func pgFixedOffsetZone(loc *time.Location, now time.Time) string {
	_, offset := now.In(loc).Zone()
	if offset == 0 {
		return "UTC"
	}
	if offset%3600 != 0 {
		return ""
	}
	// IANA Etc/GMT sign is inverted relative to ISO-8601: UTC+8 (hours=+8) -> Etc/GMT-8,
	// UTC-5 (hours=-5) -> Etc/GMT+5.
	hours := offset / 3600
	if hours < -12 || hours > 14 {
		return ""
	}
	return fmt.Sprintf("Etc/GMT%+d", -hours)
}
