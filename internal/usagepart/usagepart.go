// Package usagepart keeps usage_logs a table partitioned by month, and
// enforces how long its rows are kept.
//
// The layout. Migration 000150 builds it where the table is still empty — a
// fresh install — and Convert builds it for a table that already holds rows:
//
//   - PARTITION BY RANGE (created_at), one partition per calendar month of the
//     statistics time zone, named usage_logs_YYYY_MM: the month a user of that
//     zone means by that name, so that "keep three months" deletes what they
//     would call three months ago. The bounds are written as explicit instants,
//     so they do not move with the session.
//   - The statistics time zone is chosen once, at first-time setup, and is not
//     changed afterwards. Migration 150 runs before that choice is made and
//     lays the months out in UTC; the first renewal re-cuts them in the
//     statistics zone while the table is still empty, and the zone the months
//     are cut in is then recorded in system_settings. The months of a table
//     that already holds rows are never re-cut: Renew keeps adding them in the
//     recorded zone and says so once if the session's zone differs.
//   - usage_logs_default takes every row the months do not cover.
//   - PRIMARY KEY (id, created_at) and UNIQUE (event_id, created_at): a
//     partitioned table's unique indexes must carry the partition key. A
//     replayed billing event therefore writes the same created_at as its
//     first attempt did (service.UsageEntry.EventTime), and the inserts say
//     ON CONFLICT DO NOTHING without naming an index, which also works on a
//     plain usage_logs.
//
// Where a month starts is the database's say: it owns the time zone data, the
// same its date bucketing uses for the statistics, so a Calendar answers from
// the database rather than from Go's copy of the zone tables.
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

	// zoneKey is the row of system_settings naming the time zone the month
	// partitions are cut in.
	zoneKey = "usage_logs_partition_timezone"

	// legacyZone is the zone the months of a table partitioned before the
	// zone was recorded were cut in: migration 150 and the conversion of the
	// build that introduced partitioning both used UTC.
	legacyZone = "UTC"
)

var monthPartition = regexp.MustCompile(`^` + Table + `_([0-9]{4})_([0-9]{2})$`)

// Month is a calendar month of the time zone the months are cut in, by its
// year and its number. Where it starts and ends depends on that zone: a
// Calendar knows.
type Month struct {
	Year  int
	Month time.Month
}

// Before reports whether m comes before o.
func (m Month) Before(o Month) bool {
	return m.Year < o.Year || (m.Year == o.Year && m.Month < o.Month)
}

// After reports whether m comes after o.
func (m Month) After(o Month) bool { return o.Before(m) }

// Add is the month n calendar months from m.
func (m Month) Add(n int) Month {
	months := m.Year*12 + int(m.Month) - 1 + n
	return Month{Year: months / 12, Month: time.Month(months%12 + 1)}
}

// Partition is the name of the table that holds m's rows.
func (m Month) Partition() string {
	return fmt.Sprintf("%s_%04d_%02d", Table, m.Year, int(m.Month))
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
	return Month{Year: year, Month: time.Month(mon)}, true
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

// monthsBetween lists the months from first to last, both included.
func monthsBetween(first, last Month) []Month {
	months := []Month{}
	for m := first; !m.After(last); m = m.Add(1) {
		months = append(months, m)
	}
	return months
}

// --- the calendar ----------------------------------------------------------

// Calendar does the month arithmetic of one time zone on one database.
type Calendar struct {
	db   *gorm.DB
	zone string
}

// SessionZone is the time zone of the database session. The gateway's
// connections run in the statistics time zone.
func SessionZone(ctx context.Context, db *gorm.DB) (string, error) {
	var zone string
	if err := db.WithContext(ctx).Raw("SELECT current_setting('TimeZone')").Scan(&zone).Error; err != nil {
		return "", err
	}
	return zone, nil
}

// CalendarOf is the calendar of the session's time zone: for the gateway's
// connections, the statistics time zone.
func CalendarOf(ctx context.Context, db *gorm.DB) (*Calendar, error) {
	zone, err := SessionZone(ctx, db)
	if err != nil {
		return nil, err
	}
	return calendarOf(db, zone), nil
}

// calendarOf is the calendar of zone on db — a transaction, when the months
// it describes are created inside one.
func calendarOf(db *gorm.DB, zone string) *Calendar { return &Calendar{db: db, zone: zone} }

// Zone is the time zone whose months the calendar counts.
func (c *Calendar) Zone() string { return c.zone }

// Of is the month t falls in.
func (c *Calendar) Of(ctx context.Context, t time.Time) (Month, error) {
	var m Month
	var number int
	err := c.db.WithContext(ctx).Raw(`
		SELECT extract(year from local)::int4, extract(month from local)::int4
		FROM (SELECT (?::timestamptz) AT TIME ZONE ? AS local) l`, t, c.zone).Row().Scan(&m.Year, &number)
	if err != nil {
		return Month{}, err
	}
	m.Month = time.Month(number)
	return m, nil
}

// Start is m's first instant.
func (c *Calendar) Start(ctx context.Context, m Month) (time.Time, error) {
	return c.instant(ctx, m)
}

// End is the first instant after m.
func (c *Calendar) End(ctx context.Context, m Month) (time.Time, error) {
	return c.instant(ctx, m.Add(1))
}

func (c *Calendar) instant(ctx context.Context, m Month) (time.Time, error) {
	starts, err := c.starts(ctx, []Month{m})
	if err != nil {
		return time.Time{}, err
	}
	return starts[m], nil
}

// starts is the first instant of each of the months.
func (c *Calendar) starts(ctx context.Context, months []Month) (map[Month]time.Time, error) {
	starts := make(map[Month]time.Time, len(months))
	if len(months) == 0 {
		return starts, nil
	}
	// One round trip for them all: the months as a list of values.
	var args []any
	var values []string
	seen := make(map[Month]struct{}, len(months))
	for _, m := range months {
		if _, again := seen[m]; again {
			continue
		}
		seen[m] = struct{}{}
		values = append(values, "(?::int4, ?::int4)")
		args = append(args, m.Year, int(m.Month))
	}
	// The zone comes first: the statement asks for it before the months.
	args = append([]any{c.zone}, args...)
	rows, err := c.db.WithContext(ctx).Raw(`
		SELECT y, n, `+instantMicros(`make_timestamp(y, n, 1, 0, 0, 0) AT TIME ZONE ?`)+`
		FROM (VALUES `+strings.Join(values, ", ")+`) AS t(y, n)`, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only; rows.Err() carries the read error
	for rows.Next() {
		var year, number int
		var micros int64
		if err := rows.Scan(&year, &number, &micros); err != nil {
			return nil, err
		}
		starts[Month{Year: year, Month: time.Month(number)}] = time.UnixMicro(micros).UTC()
	}
	return starts, rows.Err()
}

// instantMicros is expr — an instant — as microseconds since the epoch, a
// bigint. Instants cross from the database as integers: what a driver does
// with the timestamps it reads, in which zone it places them, is then not
// this package's concern. A timestamp read as if it were in another zone
// has cost a month its bounds once already.
func instantMicros(expr string) string {
	return "(extract(epoch FROM (" + expr + ")) * 1000000)::bigint"
}

// Ensure creates the month partitions from first to last, both included, and
// the default partition; months that exist are left alone — whatever their
// bounds, which is how a renewal never fights the layout it finds. A month
// cannot get a partition once its rows sit in the default partition — the
// server refuses to create one over them — so that month is skipped with a
// warning and the others are still created; the error returned names the
// ones that were skipped.
func (c *Calendar) Ensure(ctx context.Context, first, last Month) error {
	months := monthsBetween(first, last)
	// The instant after the last month bounds it.
	edges := append(append([]Month{}, months...), last.Add(1))
	starts, err := c.starts(ctx, edges)
	if err != nil {
		return err
	}
	var skipped []error
	for _, m := range months {
		if err := c.createMonth(ctx, m, starts[m], starts[m.Add(1)]); err != nil {
			slog.Warn("usage_logs: month partition not created", "partition", m.Partition(), "error", err)
			skipped = append(skipped, fmt.Errorf("%s: %w", m.Partition(), err))
		}
	}
	err = c.db.WithContext(ctx).Exec("CREATE TABLE IF NOT EXISTS " + quote(DefaultPartition) +
		" PARTITION OF " + quote(Table) + " DEFAULT").Error
	if err != nil {
		skipped = append(skipped, fmt.Errorf("%s: %w", DefaultPartition, err))
	}
	return errors.Join(skipped...)
}

// createMonth makes the partition for m, bounded by two explicit instants.
func (c *Calendar) createMonth(ctx context.Context, m Month, from, to time.Time) error {
	return c.db.WithContext(ctx).Exec(fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')",
		quote(m.Partition()), quote(Table),
		from.UTC().Format(instantLayout), to.UTC().Format(instantLayout))).Error
}

// instantLayout writes an instant PostgreSQL reads back as the same instant,
// whatever the session's zone.
const instantLayout = "2006-01-02 15:04:05.999999-07:00"

// bound is a month partition as the database has it: its name, the month the
// name says, and the instants it is bounded by. lo and hi are zero when the
// server did not print them as single instants.
type bound struct {
	name   string
	month  Month
	lo, hi time.Time
}

// monthBounds lists the month partitions of usage_logs with their bounds.
func monthBounds(ctx context.Context, db *gorm.DB) ([]bound, error) {
	rows, err := db.WithContext(ctx).Raw(`
		SELECT c.relname,
		       `+instantMicros(`nullif(substring(pg_get_expr(c.relpartbound, c.oid) FROM 'FROM \(''([^'']+)''\)'), '')::timestamptz`)+`,
		       `+instantMicros(`nullif(substring(pg_get_expr(c.relpartbound, c.oid) FROM 'TO \(''([^'']+)''\)'), '')::timestamptz`)+`
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass(?) AND c.relname <> ?
		ORDER BY c.relname`, Table, DefaultPartition).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only; rows.Err() carries the read error
	var bounds []bound
	for rows.Next() {
		var b bound
		var lo, hi sql.NullInt64
		if err := rows.Scan(&b.name, &lo, &hi); err != nil {
			return nil, err
		}
		if lo.Valid {
			b.lo = time.UnixMicro(lo.Int64).UTC()
		}
		if hi.Valid {
			b.hi = time.UnixMicro(hi.Int64).UTC()
		}
		month, isMonth := monthPartitionOf(b.name)
		if !isMonth {
			continue // not named after a month
		}
		b.month = month
		bounds = append(bounds, b)
	}
	return bounds, rows.Err()
}

// alignedWith reports whether every one of the bounds is what this calendar
// makes of the month in its name.
func (c *Calendar) alignedWith(ctx context.Context, bounds []bound) (bool, error) {
	if len(bounds) == 0 {
		return true, nil
	}
	months := make([]Month, 0, 2*len(bounds))
	for _, b := range bounds {
		months = append(months, b.month, b.month.Add(1))
	}
	starts, err := c.starts(ctx, months)
	if err != nil {
		return false, err
	}
	for _, b := range bounds {
		if b.lo.IsZero() || b.hi.IsZero() || !b.lo.Equal(starts[b.month]) || !b.hi.Equal(starts[b.month.Add(1)]) {
			return false, nil
		}
	}
	return true, nil
}

// --- the layout ------------------------------------------------------------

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

// PartitionZone is the time zone the month partitions of usage_logs are cut
// in, as far as it was recorded; ok is false for a table partitioned before
// the zone was written down.
func PartitionZone(ctx context.Context, db *gorm.DB) (zone string, ok bool, err error) {
	return recordedZone(ctx, db)
}

// recordedZone reads the recorded zone.
func recordedZone(ctx context.Context, db *gorm.DB) (string, bool, error) {
	var raw sql.NullString
	if err := db.WithContext(ctx).Raw("SELECT value FROM system_settings WHERE key = ?", zoneKey).Scan(&raw).Error; err != nil {
		return "", false, err
	}
	return raw.String, raw.Valid && raw.String != "", nil
}

// recordZone writes the zone down. db is the transaction that cuts the
// months, so the two agree whatever happens in between.
func recordZone(db *gorm.DB, zone string) error {
	return db.Exec("INSERT INTO system_settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value",
		zoneKey, zone).Error
}

// --- the renewal -----------------------------------------------------------

var (
	plainNoted sync.Once
	zoneNoted  sync.Once
)

// errRowsArrived: rows were written between the look at the table and the
// lock on it, so its months cannot be re-cut.
var errRowsArrived = errors.New("usage_logs received rows before its months could be re-cut")

// Renew keeps usage_logs' months ready: last month's, in case the clock
// crossed into a new one, and six past the current, in the zone its months
// are cut in.
//
// A fresh install starts with months in UTC — migration 150 runs before the
// statistics time zone is chosen — and no zone written down. The first renewal
// that finds the table empty cuts them in the session's zone instead, the
// statistics zone, and writes that down. The statistics zone is set once, so
// from then on the two agree; should the session's zone still differ — the
// table was partitioned by a build that cut its months in UTC, or someone
// edited the database — the months stay as they are and new ones keep being
// added in the recorded zone: a new month laid over an old one would be
// refused by the server. Renew says so once per process.
//
// On a plain table it does nothing — converting it is
// `crosslink -partition-usage-logs` — and notes that once per process: the
// startup's one warning about it.
func Renew(ctx context.Context, db *gorm.DB, now time.Time) error {
	layout, err := Inspect(ctx, db)
	if err != nil {
		return err
	}
	if !layout.Exists || !layout.Partitioned {
		// The one place this is said, whatever else is switched on. It names
		// what is lost — not a setting: "raw_logs_days has no effect" read as
		// if a retention had been set when none was. A retention that is set
		// and cannot act is said by the retention itself.
		plainNoted.Do(func() {
			slog.Warn("usage_logs is not partitioned: DataLens aggregation scans the whole table and raw usage logs cannot be dropped by month; partition it with: crosslink -partition-usage-logs")
		})
		return nil
	}

	session, err := SessionZone(ctx, db)
	if err != nil {
		return err
	}
	zone, recorded, err := recordedZone(ctx, db)
	if err != nil {
		return err
	}
	if !recorded {
		// A layout made before the zone was written down. The session's zone
		// describes it, or nothing does and it is the UTC one such builds made.
		existing, err := monthBounds(ctx, db)
		if err != nil {
			return err
		}
		zone = legacyZone
		if aligned, err := calendarOf(db, session).alignedWith(ctx, existing); err != nil {
			return err
		} else if aligned {
			zone = session
		}
	}

	if zone != session {
		empty, err := withoutRows(ctx, db, layout)
		if err != nil {
			return err
		}
		if empty {
			if err := recut(ctx, db, session, now); err == nil {
				return nil
			} else if !errors.Is(err, errRowsArrived) {
				return err
			}
			// Rows arrived first: the months stay as they are.
		}
		zoneNoted.Do(func() {
			slog.Warn("usage_logs: its month partitions are cut in another time zone than the statistics; they are kept as they are and new months keep being added in that zone",
				"partition_zone", zone, "statistics_zone", session)
		})
	}
	if !recorded {
		if err := recordZone(db.WithContext(ctx), zone); err != nil {
			return err
		}
	}

	cal := calendarOf(db, zone)
	current, err := cal.Of(ctx, now)
	if err != nil {
		return err
	}
	return cal.Ensure(ctx, current.Add(-1), current.Add(monthsAhead))
}

// withoutRows reports whether usage_logs holds no row at all — neither in the
// partitioned table nor still in the one a conversion is copying.
func withoutRows(ctx context.Context, db *gorm.DB, layout Layout) (bool, error) {
	if layout.Legacy {
		return false, nil
	}
	var rows int64
	if err := db.WithContext(ctx).Raw("SELECT count(*) FROM " + quote(Table)).Scan(&rows).Error; err != nil {
		return false, err
	}
	return rows == 0, nil
}

// recut drops the month partitions there are and makes them in zone: last
// month's and six past the current. Only a table without rows is re-cut —
// nothing is moved — and that is looked at again under the lock.
func recut(ctx context.Context, db *gorm.DB, zone string, now time.Time) error {
	cal := calendarOf(db, zone)
	current, err := cal.Of(ctx, now)
	if err != nil {
		return err
	}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(fmt.Sprintf("SET LOCAL lock_timeout = '%ds'", int(lockTimeout/time.Second))).Error; err != nil {
			return err
		}
		if err := tx.Exec("LOCK TABLE " + quote(Table) + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
			return fmt.Errorf("usage_logs is busy, its queries did not finish in %s: %w", lockTimeout, err)
		}
		if empty, err := withoutRows(ctx, tx, Layout{Exists: true, Partitioned: true}); err != nil {
			return err
		} else if !empty {
			return errRowsArrived
		}
		old, err := monthBounds(ctx, tx)
		if err != nil {
			return err
		}
		for _, b := range old {
			if err := tx.Exec("DROP TABLE " + quote(b.name)).Error; err != nil {
				return fmt.Errorf("%s: %w", b.name, err)
			}
		}
		inTx := calendarOf(tx, zone)
		if err := inTx.Ensure(ctx, current.Add(-1), current.Add(monthsAhead)); err != nil {
			return err
		}
		return recordZone(tx, zone)
	})
	if err != nil {
		return err
	}
	slog.Info("usage_logs: month partitions cut in the statistics time zone", "zone", zone,
		"from", current.Add(-1).Partition(), "to", current.Add(monthsAhead).Partition())
	return nil
}

// quote is s as a quoted identifier.
func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
