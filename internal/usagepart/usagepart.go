// Package usagepart keeps usage_logs a table partitioned by month, and
// enforces how long its rows are kept.
//
// The layout. Migration 000150 builds it where the table is still empty — a
// fresh install — and Convert builds it for a table that already holds rows:
//
//   - PARTITION BY RANGE (created_at), one partition per UTC calendar month,
//     named usage_logs_YYYY_MM. The bounds are written as explicit instants
//     ('… 00:00:00+00'), so no session time zone is involved: which month a
//     partition covers does not depend on the statistics zone, and changing
//     that zone later cannot make a new month overlap an old one.
//   - usage_logs_default takes every row the months do not cover.
//   - PRIMARY KEY (id, created_at) and UNIQUE (event_id, created_at): a
//     partitioned table's unique indexes must carry the partition key. A
//     replayed billing event therefore writes the same created_at as its
//     first attempt did (service.UsageEntry.EventTime), and the inserts say
//     ON CONFLICT DO NOTHING without naming an index, which also works on a
//     plain usage_logs.
package usagepart

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/config"
	"gorm.io/gorm"
)

const (
	// Table is the usage log table.
	Table = "usage_logs"
	// LegacyTable holds the rows of the plain table a conversion replaced,
	// for as long as the operator keeps it.
	LegacyTable = "usage_logs_legacy"
	// DefaultPartition is where rows land that no month partition covers.
	DefaultPartition = Table + "_default"
	// EventIDIndex is the unique index a replayed billing event lands on. It
	// carries created_at because the table may be partitioned.
	EventIDIndex = "idx_usage_logs_event_id_created_at"

	// monthsAhead is how many months past the current one the renewal keeps
	// ready, so that a new month never has to fall into the default
	// partition.
	monthsAhead = 6

	// MinRetentionDays is the shortest raw-log retention that is enforced
	// (config.RawLogsMinRetentionDays). A month is dropped only once all of
	// it is older than the retention, so this keeps at least the two most
	// recent whole months — longer than any budget period and the window the
	// budget calibration and the pricing volume tiers read raw rows for.
	MinRetentionDays = config.RawLogsMinRetentionDays
)

var monthPartition = regexp.MustCompile(`^` + Table + `_([0-9]{4})_([0-9]{2})$`)

// Month is a calendar month, cut on the first instant of the month in UTC.
type Month struct{ time.Time }

// MonthOf is the month t falls in.
func MonthOf(t time.Time) Month {
	t = t.UTC()
	return Month{time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)}
}

// Add is the month n calendar months from m.
func (m Month) Add(n int) Month { return Month{m.AddDate(0, n, 0)} }

// End is the first instant after the month.
func (m Month) End() time.Time { return m.Add(1).Time }

// Partition is the name of the table that holds m's rows.
func (m Month) Partition() string {
	return fmt.Sprintf("%s_%04d_%02d", Table, m.Year(), int(m.Month()))
}

// monthPartitionOf reads the month back out of a partition's name. ok is
// false for anything that is not a month partition of usage_logs.
func monthPartitionOf(name string) (m Month, ok bool) {
	parts := monthPartition.FindStringSubmatch(name)
	if parts == nil {
		return Month{}, false
	}
	year, errYear := strconv.Atoi(parts[1])
	mon, errMon := strconv.Atoi(parts[2])
	if errYear != nil || errMon != nil || mon < 1 || mon > 12 {
		return Month{}, false
	}
	return Month{time.Date(year, time.Month(mon), 1, 0, 0, 0, 0, time.UTC)}, true
}

// Months lists the month partitions usage_logs has, oldest first.
func Months(ctx context.Context, db *gorm.DB) ([]Month, error) {
	var names []string
	if err := db.WithContext(ctx).Raw(`
		SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass(?) AND c.relkind = 'r'
		ORDER BY c.relname`, Table).Scan(&names).Error; err != nil {
		return nil, err
	}
	var months []Month
	for _, name := range names {
		if m, ok := monthPartitionOf(name); ok {
			months = append(months, m)
		}
	}
	return months, nil
}

// EnsureMonths creates the month partitions from first to last, both
// included, and the default partition; months that exist are left alone. A
// month cannot get a partition once its rows sit in the default partition —
// the server refuses to create one over them — so that month is skipped with
// a warning and the others are still created; the error returned names the
// ones that were skipped.
func EnsureMonths(ctx context.Context, db *gorm.DB, first, last Month) error {
	var skipped []error
	for m := first; !m.After(last.Time); m = m.Add(1) {
		if err := createMonth(ctx, db, m); err != nil {
			slog.Warn("usage_logs: month partition not created", "partition", m.Partition(), "error", err)
			skipped = append(skipped, fmt.Errorf("%s: %w", m.Partition(), err))
		}
	}
	err := db.WithContext(ctx).Exec("CREATE TABLE IF NOT EXISTS " + quote(DefaultPartition) +
		" PARTITION OF " + quote(Table) + " DEFAULT").Error
	if err != nil {
		skipped = append(skipped, fmt.Errorf("%s: %w", DefaultPartition, err))
	}
	return errors.Join(skipped...)
}

// createMonth makes the partition for m, bounded by explicit instants.
func createMonth(ctx context.Context, db *gorm.DB, m Month) error {
	return db.WithContext(ctx).Exec(fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s 00:00:00+00') TO ('%s 00:00:00+00')",
		quote(m.Partition()), quote(Table),
		m.Format("2006-01-02"), m.End().Format("2006-01-02"))).Error
}

// Layout is what the usage_logs tables look like.
type Layout struct {
	Exists      bool // usage_logs is there at all
	Partitioned bool // it is a partitioned table
	Legacy      bool // usage_logs_legacy is still there: a conversion is copying its rows, or finished and the operator kept it
}

// Inspect reports the layout.
func Inspect(ctx context.Context, db *gorm.DB) (Layout, error) {
	var layout Layout
	var relkind sql.NullString
	if err := db.WithContext(ctx).Raw(
		"SELECT c.relkind::text FROM pg_class c WHERE c.oid = to_regclass(?)", Table).Scan(&relkind).Error; err != nil {
		return layout, err
	}
	layout.Exists = relkind.Valid
	layout.Partitioned = relkind.String == "p"
	if err := db.WithContext(ctx).Raw(
		"SELECT to_regclass(?) IS NOT NULL", LegacyTable).Scan(&layout.Legacy).Error; err != nil {
		return layout, err
	}
	return layout, nil
}

var plainNoted sync.Once

// Renew keeps usage_logs' months ready: last month's, in case the clock
// crossed into a new one, and six past the current. On a plain table it does
// nothing — converting it is `crosslink -partition-usage-logs` — and notes
// once per process that its rows are kept for good until then.
func Renew(ctx context.Context, db *gorm.DB, now time.Time) error {
	layout, err := Inspect(ctx, db)
	if err != nil {
		return err
	}
	if !layout.Exists || !layout.Partitioned {
		plainNoted.Do(func() {
			slog.Warn("usage_logs is not partitioned: its rows are kept for good and raw_logs_days has no effect on it; partition it with: crosslink -partition-usage-logs")
		})
		return nil
	}
	current := MonthOf(now)
	return EnsureMonths(ctx, db, current.Add(-1), current.Add(monthsAhead))
}

// quote is s as a quoted identifier.
func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
