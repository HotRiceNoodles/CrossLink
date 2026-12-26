package usagepart

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// ConvertOptions is how a conversion is run.
type ConvertOptions struct {
	// BatchSize is how many rows one copy statement moves. 0 is DefaultBatchSize.
	BatchSize int
	// DryRun reports what a conversion would do and changes nothing.
	DryRun bool
	// DropLegacy drops usage_logs_legacy once every one of its rows is
	// verified in the partitioned table. Without it the legacy table stays
	// for the operator to drop after looking at it.
	DropLegacy bool
	// Progress, when set, is told after each batch how many rows this run
	// has moved so far.
	Progress func(copied int64)
}

// ConvertReport is what Convert found and did.
type ConvertReport struct {
	Layout      Layout    // as found
	AlreadyDone bool      // usage_logs was partitioned and nothing was left to copy
	Swapped     bool      // this run replaced the plain table with the partitioned one
	Rows        int64     // rows the table the copy reads held: the plain usage_logs, or usage_logs_legacy on a resumed conversion (an estimate for a large table on a dry run)
	From        time.Time // created_at of its oldest row; zero when there are none
	Until       time.Time // created_at of its newest row
	Copied      int64     // rows this run moved
	LegacyKept  bool      // usage_logs_legacy is still there
	Months      []Month   // month partitions that exist afterwards
	Zone        string    // the time zone its months are cut in: the session's for a plain table
}

const (
	// DefaultBatchSize is how many rows one copy statement moves unless told otherwise.
	DefaultBatchSize = 50000
	// exactCountBelow is the estimated size under which the rows are counted
	// one by one; above it the estimate is reported.
	exactCountBelow = 1_000_000
	// lockTimeout bounds how long the swap waits for queries on usage_logs
	// to finish before giving up.
	lockTimeout = 30 * time.Second

	// cursorKey and doneKey are rows of system_settings: where the copy
	// stopped, and that the table was partitioned by the command.
	cursorKey = "usage_logs_partition_migrate_cursor"
	doneKey   = "usage_logs_partitioned"

	plainEventIDIndex = "idx_usage_logs_event_id"
)

var (
	// ErrNoTable: there is no usage_logs to convert.
	ErrNoTable = errors.New("usage_logs: no such table")
	// ErrLayoutChanged: another process converted usage_logs first.
	ErrLayoutChanged = errors.New("usage_logs changed while it was being converted; run the conversion again")
)

// Convert turns a plain usage_logs into the partitioned one, for a table
// that already holds rows: migration 000150 leaves those alone, because
// copying them cannot be done inside a startup migration.
//
// It runs while the gateway serves. The table is swapped in one short
// transaction — from its commit on, writes land in the partitioned table,
// with the same indexes, the same foreign keys and the same sequence for ids
// — and the rows are then moved from the old table in batches, each with its
// cursor committed, so an interrupted conversion resumes where it stopped.
// When every row is verified the old table is dropped, if asked to.
//
// Nothing about the table's columns is spelled out here: the old table's
// indexes and foreign keys are read from the catalog and rebuilt on the new
// one under their own names, so a later migration may change them freely.
// The layout is the one migration 150 builds; a test compares the two. The
// months are cut in the session's time zone — the statistics zone, for the
// gateway's configuration — and the zone is written down with them; the
// migration, which runs before that zone is chosen, cuts them in UTC until
// the first renewal re-cuts them.
//
// Usage logs may keep being written while the conversion runs. A binary from
// before the table was partitioned cannot write to it afterwards: it names
// the unique index on event_id alone, which a partitioned table cannot have.
// Going back to one takes migration 150's down, which merges the months back
// into a plain table.
func Convert(ctx context.Context, db *gorm.DB, opt ConvertOptions) (ConvertReport, error) {
	if opt.BatchSize <= 0 {
		opt.BatchSize = DefaultBatchSize
	}
	var rep ConvertReport
	layout, err := Inspect(ctx, db)
	if err != nil {
		return rep, err
	}
	rep.Layout = layout
	if !layout.Exists {
		return rep, ErrNoTable
	}
	if layout.Partitioned && !layout.Legacy {
		rep.AlreadyDone = true
		return rep, nil
	}
	if !layout.Partitioned && layout.Legacy {
		return rep, fmt.Errorf("usage_logs is a plain table and usage_logs_legacy is already there: an earlier conversion stopped halfway, or someone made that table by hand; nothing was changed. Move usage_logs_legacy away to convert, or drop it if it holds nothing you need")
	}

	now := time.Now()
	// A plain table gets its months in the session's time zone; a partitioned
	// one keeps the zone its months were cut in.
	zone, err := SessionZone(ctx, db)
	if err != nil {
		return rep, err
	}
	if layout.Partitioned {
		if recorded, ok, err := PartitionZone(ctx, db); err != nil {
			return rep, err
		} else if ok {
			zone = recorded
		}
	}
	rep.Zone = zone
	cal := calendarOf(db, zone)

	var ext extent
	if !layout.Partitioned {
		if ext, err = extentOf(ctx, db, Table); err != nil {
			return rep, err
		}
		rep.Rows, rep.From, rep.Until = ext.rows, ext.from, ext.until
		months, err := monthsAround(ctx, cal, ext, now)
		if err != nil {
			return rep, err
		}
		if opt.DryRun {
			rep.Months = monthsBetween(months[0], months[1])
			return rep, nil
		}
		if err := swap(ctx, db, cal, months[0], months[1]); err != nil {
			return rep, err
		}
		rep.Swapped = true
	} else {
		// Partitioned, with the old table still there: a conversion stopped
		// halfway, or finished and the operator kept it. What the old table
		// holds is reported the same way whether this run only looks or copies.
		if ext, err = extentOf(ctx, db, LegacyTable); err != nil {
			return rep, err
		}
		rep.Rows, rep.From, rep.Until = ext.rows, ext.from, ext.until
		if rep.Months, err = Months(ctx, db); err != nil {
			return rep, err
		}
		if opt.DryRun {
			return rep, nil
		}
	}

	rep.Copied, err = copyLegacy(ctx, db, opt)
	if err != nil {
		rep.LegacyKept = true
		return rep, fmt.Errorf("copying usage_logs_legacy stopped after %d rows: %w — the legacy table and the cursor are kept; run the conversion again to resume", rep.Copied, err)
	}
	if err := verifyLegacy(ctx, db); err != nil {
		rep.LegacyKept = true
		return rep, err
	}
	if err := clearCursor(ctx, db); err != nil {
		return rep, err
	}
	if err := markDone(ctx, db); err != nil {
		return rep, err
	}
	rep.LegacyKept = !opt.DropLegacy
	if opt.DropLegacy {
		if err := db.WithContext(ctx).Exec("DROP TABLE " + quote(LegacyTable)).Error; err != nil {
			return rep, fmt.Errorf("every row is in the partitioned table, but usage_logs_legacy could not be dropped: %w", err)
		}
	}
	rep.Months, err = Months(ctx, db)
	return rep, err
}

// extent is how many rows a table holds and over what time.
type extent struct {
	rows        int64
	from, until time.Time
}

// extentOf measures a table. reltuples is the planner's estimate, which for
// a large table is reported instead of counting.
func extentOf(ctx context.Context, db *gorm.DB, table string) (extent, error) {
	var ext extent
	var estimate sql.NullInt64
	if err := db.WithContext(ctx).Raw(
		"SELECT GREATEST(c.reltuples, 0)::bigint FROM pg_class c WHERE c.oid = to_regclass(?)", table).Scan(&estimate).Error; err != nil {
		return ext, err
	}
	if ext.rows = estimate.Int64; !estimate.Valid || ext.rows < exactCountBelow {
		if err := db.WithContext(ctx).Raw("SELECT count(*) FROM " + quote(table)).Scan(&ext.rows).Error; err != nil {
			return ext, err
		}
	}
	var from, until sql.NullTime
	if err := db.WithContext(ctx).Raw("SELECT min(created_at), max(created_at) FROM "+quote(table)).Row().Scan(&from, &until); err != nil {
		return ext, err
	}
	if from.Valid {
		ext.from, ext.until = from.Time, until.Time
	}
	return ext, nil
}

// monthsLimit bounds how far back and ahead of now a conversion makes
// months. A row stamped decades away — a broken clock — must not turn into
// thousands of empty partitions inside the swap's exclusive lock; such rows
// go to the default partition.
const monthsLimit = 240

// monthsAround is the range of months a conversion of a table with the extent
// ext makes ready around now: first and last. It asks cal what months the
// rows and now fall in.
func monthsAround(ctx context.Context, cal *Calendar, ext extent, now time.Time) ([2]Month, error) {
	var rangeOf [2]Month
	current, err := cal.Of(ctx, now)
	if err != nil {
		return rangeOf, err
	}
	var oldest, newest Month
	if !ext.from.IsZero() {
		if oldest, err = cal.Of(ctx, ext.from); err != nil {
			return rangeOf, err
		}
	}
	if !ext.until.IsZero() {
		if newest, err = cal.Of(ctx, ext.until); err != nil {
			return rangeOf, err
		}
	}
	rangeOf[0], rangeOf[1] = monthsFor(oldest, newest, current)
	return rangeOf, nil
}

// monthsFor is the range of months a conversion makes ready: the months the
// rows span — oldest and newest are zero when there are none — three beyond
// the newest of them, and what the renewal keeps.
func monthsFor(oldest, newest, now Month) (first, last Month) {
	first, last = now.Add(-1), now.Add(monthsAhead)
	if oldest != (Month{}) && oldest.Before(first) {
		first = oldest
	}
	if newest != (Month{}) {
		if beyond := newest.Add(3); beyond.After(last) {
			last = beyond
		}
	}
	if bound := now.Add(-monthsLimit); first.Before(bound) {
		first = bound
	}
	if bound := now.Add(monthsLimit); last.After(bound) {
		last = bound
	}
	return first, last
}

// object is a named index or foreign key of a table, with the statement that
// creates it.
type object struct {
	Name string
	Def  string
}

// shape is what a plain usage_logs looks like, other than its primary key
// and its unique index on event_id, which the partitioned table builds
// differently.
type shape struct {
	primaryKey  string
	sequence    string // behind id's default; "" when there is none
	indexes     []object
	foreignKeys []object
}

var sequenceOfID = regexp.MustCompile(`nextval\('([^']+)'`)

// readShape reads usage_logs' primary key, sequence, indexes and foreign
// keys from the catalog.
func readShape(ctx context.Context, tx *gorm.DB) (shape, error) {
	var s shape
	rel := regclass(Table)
	if err := tx.WithContext(ctx).Raw("SELECT conname FROM pg_constraint WHERE conrelid = " + rel + " AND contype = 'p'").Scan(&s.primaryKey).Error; err != nil {
		return s, err
	}
	if err := tx.WithContext(ctx).Raw(`
		SELECT c.relname AS name, pg_get_indexdef(c.oid) AS def
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = ` + rel + ` AND NOT i.indisprimary
		ORDER BY c.relname`).Scan(&s.indexes).Error; err != nil {
		return s, err
	}
	kept := s.indexes[:0]
	for _, ix := range s.indexes {
		if ix.Name != plainEventIDIndex {
			kept = append(kept, ix)
		}
	}
	s.indexes = kept
	if err := tx.WithContext(ctx).Raw(`
		SELECT conname AS name, pg_get_constraintdef(oid) AS def
		FROM pg_constraint WHERE conrelid = ` + rel + ` AND contype = 'f'
		ORDER BY conname`).Scan(&s.foreignKeys).Error; err != nil {
		return s, err
	}
	var idDefault sql.NullString
	if err := tx.WithContext(ctx).Raw(`
		SELECT pg_get_expr(d.adbin, d.adrelid)
		FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		WHERE d.adrelid = ` + rel + ` AND a.attname = 'id'`).Scan(&idDefault).Error; err != nil {
		return s, err
	}
	if m := sequenceOfID.FindStringSubmatch(idDefault.String); m != nil {
		s.sequence = m[1]
	}
	return s, nil
}

// legacyName is the name usage_logs_legacy keeps an index or constraint
// under, so that the partitioned table can have the name it had. Identifier
// names are at most 63 characters; a long one keeps its beginning and gets a
// digest of itself.
func legacyName(name string) string {
	const suffix, limit = "_legacy", 63
	if len(name)+len(suffix) <= limit {
		return name + suffix
	}
	sum := sha256.Sum256([]byte(name))
	return name[:limit-len(suffix)-9] + suffix + "_" + hex.EncodeToString(sum[:4])
}

// swap replaces the plain usage_logs with the partitioned one, in one
// transaction: from its commit on, writes land in the new table. The old one
// stays as usage_logs_legacy for the copy, with its indexes and constraints
// under legacy names. The transaction holds an exclusive lock on usage_logs,
// so it is kept to statements on an empty table — all of them instant.
func swap(ctx context.Context, db *gorm.DB, cal *Calendar, first, last Month) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(fmt.Sprintf("SET LOCAL lock_timeout = '%ds'", int(lockTimeout/time.Second))).Error; err != nil {
			return err
		}
		if err := tx.Exec("LOCK TABLE " + quote(Table) + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
			return fmt.Errorf("usage_logs is busy, its queries did not finish in %s: %w", lockTimeout, err)
		}
		var relkind sql.NullString
		if err := tx.Raw("SELECT c.relkind::text FROM pg_class c WHERE c.oid = to_regclass(?)", Table).Scan(&relkind).Error; err != nil {
			return err
		}
		if !relkind.Valid || relkind.String != "r" {
			return ErrLayoutChanged
		}
		s, err := readShape(ctx, tx)
		if err != nil {
			return err
		}

		live, legacy := quote(Table), quote(LegacyTable)
		// Read before the rename: an index definition names the table it is
		// on, and these have to say usage_logs.
		steps := []string{"ALTER TABLE " + live + " RENAME TO " + legacy}
		if s.primaryKey != "" {
			steps = append(steps, "ALTER TABLE "+legacy+" RENAME CONSTRAINT "+quote(s.primaryKey)+" TO "+quote(legacyName(s.primaryKey)))
		}
		for _, ix := range s.indexes {
			steps = append(steps, "ALTER INDEX "+quote(ix.Name)+" RENAME TO "+quote(legacyName(ix.Name)))
		}
		for _, fk := range s.foreignKeys {
			steps = append(steps, "ALTER TABLE "+legacy+" RENAME CONSTRAINT "+quote(fk.Name)+" TO "+quote(legacyName(fk.Name)))
		}
		steps = append(steps, "CREATE TABLE "+live+" (LIKE "+legacy+" INCLUDING DEFAULTS INCLUDING CONSTRAINTS) PARTITION BY RANGE (created_at)")
		if s.sequence != "" {
			// The sequence belongs to the old table: make it the new one's,
			// or dropping the old table would drop it.
			steps = append(steps, "ALTER SEQUENCE "+quote(s.sequence)+" OWNED BY "+live+".id")
		}
		steps = append(steps,
			"ALTER TABLE "+live+" ADD PRIMARY KEY (id, created_at)",
			"CREATE UNIQUE INDEX "+quote(EventIDIndex)+" ON "+live+" (event_id, created_at)",
		)
		for _, ix := range s.indexes {
			steps = append(steps, ix.Def)
		}
		for _, fk := range s.foreignKeys {
			steps = append(steps, "ALTER TABLE "+live+" ADD CONSTRAINT "+quote(fk.Name)+" "+fk.Def)
		}
		for _, stmt := range steps {
			if err := tx.Exec(stmt).Error; err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
		// The months, and the zone they are cut in, land with the table.
		if err := calendarOf(tx, cal.zone).Ensure(ctx, first, last); err != nil {
			return err
		}
		return recordZone(tx, cal.zone)
	})
}

// commonColumns lists, in usage_logs' order, the columns usage_logs and
// usage_logs_legacy both have.
func commonColumns(ctx context.Context, db *gorm.DB) ([]string, error) {
	const columns = `SELECT attname FROM pg_attribute
		WHERE attrelid = to_regclass(?) AND attnum > 0 AND NOT attisdropped ORDER BY attnum`
	var live, legacy []string
	if err := db.WithContext(ctx).Raw(columns, Table).Scan(&live).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Raw(columns, LegacyTable).Scan(&legacy).Error; err != nil {
		return nil, err
	}
	inLegacy := map[string]bool{}
	for _, c := range legacy {
		inLegacy[c] = true
	}
	var common []string
	for _, c := range live {
		if inLegacy[c] {
			common = append(common, c)
		}
	}
	if len(common) == 0 {
		return nil, errors.New("usage_logs and usage_logs_legacy have no column in common")
	}
	return common, nil
}

// copyLegacy moves usage_logs_legacy's rows into usage_logs in batches. A
// batch takes the next ids from the legacy table, copies them and records
// the last id copied, all in one transaction: after an interruption the next
// run starts after the last id that was committed. Rows the gateway wrote
// into the partitioned table meanwhile have ids of their own — both tables
// take them from the same sequence — so nothing collides, and a row that is
// already there is skipped.
func copyLegacy(ctx context.Context, db *gorm.DB, opt ConvertOptions) (int64, error) {
	columns, err := commonColumns(ctx, db)
	if err != nil {
		return 0, err
	}
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = quote(c)
	}
	list := strings.Join(quoted, ", ")
	legacy := quote(LegacyTable)

	cursor, err := loadCursor(ctx, db)
	if err != nil {
		return 0, err
	}
	var copied int64
	for {
		var last int64
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// A batch of a large table may well run longer than the runtime
			// statement cap.
			if err := tx.Exec("SET LOCAL statement_timeout = 0").Error; err != nil {
				return err
			}
			row := tx.Raw("SELECT COALESCE(MAX(id), 0) FROM (SELECT id FROM "+legacy+" WHERE id > ? ORDER BY id LIMIT ?) AS batch",
				cursor, opt.BatchSize).Row()
			if err := row.Scan(&last); err != nil {
				return err
			}
			if last == 0 {
				return nil
			}
			res := tx.Exec("INSERT INTO "+quote(Table)+" ("+list+") SELECT "+list+" FROM "+legacy+
				" WHERE id > ? AND id <= ? ON CONFLICT DO NOTHING", cursor, last)
			if res.Error != nil {
				return res.Error
			}
			if err := saveCursor(tx, last); err != nil {
				return err
			}
			copied += res.RowsAffected
			return nil
		})
		if err != nil {
			return copied, err
		}
		if last == 0 {
			return copied, nil
		}
		cursor = last
		if opt.Progress != nil {
			opt.Progress(copied)
		}
	}
}

// verifyLegacy counts the legacy rows that are not in the partitioned table.
// It must find none before the legacy table may go.
func verifyLegacy(ctx context.Context, db *gorm.DB) error {
	var missing int64
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// On a large table the count outruns a runtime statement cap.
		if err := tx.Exec("SET LOCAL statement_timeout = 0").Error; err != nil {
			return err
		}
		return tx.Raw(`
			SELECT count(*) FROM ` + quote(LegacyTable) + ` l
			WHERE NOT EXISTS (SELECT 1 FROM ` + quote(Table) + ` u WHERE u.id = l.id AND u.created_at = l.created_at)`).
			Scan(&missing).Error
	})
	if err != nil {
		return err
	}
	if missing != 0 {
		return fmt.Errorf("%d rows of usage_logs_legacy are not in usage_logs; the legacy table is kept", missing)
	}
	return nil
}

func loadCursor(ctx context.Context, db *gorm.DB) (int64, error) {
	var raw sql.NullString
	if err := db.WithContext(ctx).Raw("SELECT value FROM system_settings WHERE key = ?", cursorKey).Scan(&raw).Error; err != nil {
		return 0, err
	}
	if !raw.Valid {
		return 0, nil
	}
	cursor, err := strconv.ParseInt(raw.String, 10, 64)
	if err != nil {
		// Not a number: the copy starts over. It is idempotent.
		return 0, nil
	}
	if cursor < 0 {
		cursor = 0
	}
	return cursor, nil
}

func saveCursor(tx *gorm.DB, cursor int64) error {
	return tx.Exec("INSERT INTO system_settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value",
		cursorKey, strconv.FormatInt(cursor, 10)).Error
}

// regclass is table as a regclass literal, for the catalog queries: the name
// resolves the way an unquoted one in a statement does, through the search
// path.
func regclass(table string) string { return "'" + strings.ReplaceAll(table, "'", "''") + "'::regclass" }

func clearCursor(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Exec("DELETE FROM system_settings WHERE key = ?", cursorKey).Error
}

func markDone(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Exec("INSERT INTO system_settings (key, value) VALUES (?, 'true') ON CONFLICT (key) DO UPDATE SET value = 'true'",
		doneKey).Error
}
