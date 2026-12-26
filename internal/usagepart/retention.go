package usagepart

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

var (
	// ErrRetentionTooShort: the retention is neither 0 nor at least
	// MinRetentionDays.
	ErrRetentionTooShort = fmt.Errorf("raw_logs_days must be 0 (keep the rows for good) or at least %d", MinRetentionDays)
	// ErrNotPartitioned: usage_logs is a plain table, so no month can be
	// dropped whole. Partition it first (Convert).
	ErrNotPartitioned = errors.New("usage_logs is not partitioned")
	// ErrExportDir: no directory was given to write the exported months to.
	// Nothing is dropped without one.
	ErrExportDir = errors.New("no directory to export dropped months to")
	// ErrExportUnsupported: the database driver cannot stream a partition's
	// rows to the gateway, so they cannot be exported and the month is kept.
	// That is the case on anything but the PostgreSQL driver.
	ErrExportUnsupported = errors.New("this database connection cannot export a partition; the month is kept")
)

// Dropped is one month that retention removed.
type Dropped struct {
	Month Month
	Rows  int64
	File  string // the gzipped copy of the month's rows; "" when an identical copy was already there
}

// RetentionReport lists what retention did.
type RetentionReport struct {
	Dropped []Dropped
}

// EnforceRetention drops every month partition of usage_logs that ends by
// now minus days — all of its rows are older than that. Dropping a partition
// is a stroke of the pen, whatever it holds, and it is not reversible: so the
// month's rows are written to exportDir first — as <partition>.copy.gz,
// PostgreSQL's COPY text format behind a first line naming the partition
// and its columns — the copy's line count is checked against the partition,
// and a month whose copy does not match is kept. Exported copies are the
// operator's to keep; the gateway never deletes one.
//
// Only the month partitions are candidates. usage_logs_default is never
// dropped: it is where new rows go until their month exists.
//
// What makes a month old is where the database says it ends — the bounds the
// partition was created with — not what its name says: where a month ends is
// the time zone's say (see Renew). A partition not bounded by two instants
// is kept.
//
// A month that could not be dropped does not stop the others; the error
// returned names each of them.
func EnforceRetention(ctx context.Context, db *gorm.DB, now time.Time, days int, exportDir string) (RetentionReport, error) {
	var rep RetentionReport
	if days == 0 {
		return rep, nil
	}
	if days < MinRetentionDays {
		return rep, fmt.Errorf("%w: got %d", ErrRetentionTooShort, days)
	}
	layout, err := Inspect(ctx, db)
	if err != nil {
		return rep, err
	}
	if !layout.Exists || !layout.Partitioned {
		return rep, ErrNotPartitioned
	}
	if exportDir == "" {
		return rep, ErrExportDir
	}
	if err := os.MkdirAll(exportDir, 0o755); err != nil {
		return rep, fmt.Errorf("export directory: %w", err)
	}

	cutoff := now.AddDate(0, 0, -days)
	bounds, err := monthBounds(ctx, db)
	if err != nil {
		return rep, err
	}
	var errs []error
	for _, b := range bounds {
		if b.lo.IsZero() || b.hi.IsZero() {
			// Not bounded by two instants: how old it is cannot be told from here.
			slog.Warn("usage_logs: a month partition not bounded by two instants is kept", "partition", b.name)
			continue
		}
		if b.hi.After(cutoff) {
			continue // the month reaches past the cutoff: not all of it is old
		}
		// The bounds say the month; its rows are looked at all the same.
		var reaches bool
		err := db.WithContext(ctx).Raw("SELECT EXISTS (SELECT 1 FROM "+quote(b.name)+" WHERE created_at >= ?)", cutoff).Scan(&reaches).Error
		if err != nil {
			errs = append(errs, fmt.Errorf("%s kept: %w", b.name, err))
			continue
		}
		if reaches {
			slog.Warn("usage_logs: a month partition holds rows newer than its bounds; kept", "partition", b.name)
			continue
		}
		file, rows, err := exportPartition(ctx, db, b.name, exportDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s kept: %w", b.name, err))
			continue
		}
		if err := db.WithContext(ctx).Exec("DROP TABLE " + quote(b.name)).Error; err != nil {
			errs = append(errs, fmt.Errorf("%s: rows exported to %s, but the partition was not dropped: %w", b.name, file, err))
			continue
		}
		slog.Info("usage_logs: month dropped", "partition", b.name, "rows", rows, "exported_to", file)
		rep.Dropped = append(rep.Dropped, Dropped{Month: b.month, Rows: rows, File: file})
	}
	return rep, errors.Join(errs...)
}

// exportFile is the name of the copy of a partition's rows under the export
// directory.
func exportFile(exportDir, partition string) string {
	return filepath.Join(exportDir, partition+".copy.gz")
}

// copyHeader opens a copy: "crosslink-copy", the partition, its columns.
const copyHeader = "crosslink-copy"

// exportPartition copies a partition's rows into exportDir and reports how
// many it wrote. The partition is counted and copied in one snapshot, so
// the number of lines written is the number of rows it held.
//
// A copy that is already there — an earlier run exported the month and then
// did not get to drop it — is checked against the partition and kept. Any
// mismatch leaves the partition alone.
func exportPartition(ctx context.Context, db *gorm.DB, partition, exportDir string) (string, int64, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return "", 0, err
	}
	// One connection of the pool, held for the whole export: the copy
	// streams over it.
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = conn.Close() }() // returned to the pool; nothing rides on the close

	var pgxConn *pgx.Conn
	err = conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return ErrExportUnsupported
		}
		pgxConn = c.Conn()
		return nil
	})
	if err != nil {
		return "", 0, err
	}

	tx, err := pgxConn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // nothing left to roll back once committed
	// A big month streams for longer than the runtime statement cap.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return "", 0, err
	}
	var rows int64
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+quote(partition)).Scan(&rows); err != nil {
		return "", 0, err
	}

	file := exportFile(exportDir, partition)
	if _, err := os.Stat(file); err == nil {
		have, err := countCopyRows(file)
		if err != nil {
			return "", 0, fmt.Errorf("the copy %s that is already there cannot be read: %w", file, err)
		}
		if have != rows {
			return "", 0, fmt.Errorf("the copy %s that is already there holds %d rows and the partition %d; move it away", file, have, rows)
		}
		return "", rows, nil
	}

	columns, err := partitionColumns(ctx, tx, partition)
	if err != nil {
		return "", 0, err
	}
	partial, err := os.CreateTemp(exportDir, "."+partition+".*.partial")
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = os.Remove(partial.Name()) }() // best effort: the copy takes its final name only once it is verified
	written, err := writeCopy(partial, partition, columns, rows, pgxConn, ctx)
	if err != nil {
		_ = partial.Close()
		return "", 0, err
	}
	// A failed close means buffered bytes never reached the disk (full disk, a
	// network volume): the copy is incomplete, so it must NOT be committed and
	// renamed — that would present a truncated archive as a kept one, and the
	// month would then be dropped as "exported".
	if err := partial.Close(); err != nil {
		return "", 0, fmt.Errorf("close partial archive %s: %w", partial.Name(), err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, err
	}
	if err := os.Rename(partial.Name(), file); err != nil {
		return "", 0, err
	}
	return file, written, nil
}

// writeCopy streams the partition into f, behind the header, and reports
// how many rows it wrote.
func writeCopy(f *os.File, partition string, columns []string, rows int64, conn *pgx.Conn, ctx context.Context) (int64, error) {
	gz := gzip.NewWriter(f)
	counter := &lineCounter{Writer: gz}
	_, err := gz.Write([]byte(copyHeader + "\t" + partition + "\t" + strings.Join(columns, "\t") + "\n"))
	if err == nil {
		_, err = conn.PgConn().CopyTo(ctx, counter, "COPY "+quote(partition)+" TO STDOUT (FORMAT text)")
	}
	if err == nil {
		err = gz.Close()
	}
	if err != nil {
		return 0, fmt.Errorf("copying %s: %w", partition, err)
	}
	if counter.lines != rows {
		return 0, fmt.Errorf("the copy of %s holds %d rows and the partition %d", partition, counter.lines, rows)
	}
	return counter.lines, nil
}

// partitionColumns lists a partition's columns in order.
func partitionColumns(ctx context.Context, tx pgx.Tx, partition string) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT attname FROM pg_attribute WHERE attrelid = to_regclass($1) AND attnum > 0 AND NOT attisdropped ORDER BY attnum", partition)
	if err != nil {
		return nil, err
	}
	defer rows.Close() // pgx Rows.Close returns nothing; rows.Err() carries the read error
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	return columns, rows.Err()
}

// countCopyRows reads a copy back and counts its rows, the header aside.
func countCopyRows(file string) (int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }() // read-only handle
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, err
	}
	counter := &lineCounter{Writer: io.Discard}
	_, err = io.Copy(counter, gz)
	if err != nil {
		return 0, err
	}
	if counter.lines == 0 {
		return 0, errors.New("no header line")
	}
	return counter.lines - 1, nil
}

// lineCounter counts the lines written through it. A COPY text stream has
// exactly one per row: line breaks inside values are escaped.
type lineCounter struct {
	io.Writer
	lines int64
}

func (c *lineCounter) Write(p []byte) (int, error) {
	c.lines += int64(bytes.Count(p, []byte{'\n'}))
	return c.Writer.Write(p)
}
