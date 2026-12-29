package repository

import (
	"context"
	"errors"
	"strings"

	"github.com/crosslink/internal/model"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Billing lines: what one usage row's cost was made of (model.UsageBillingLine).
// The lines are written with their usage row, in one transaction, so a row
// and its lines are either both there or neither — and so that the lines can
// never hold a billing row back: a write whose usage rows went in and only
// its lines failed reports that as a LinesWriteError, and the caller writes
// the usage rows alone (service.UsageService).

// LinesWriteError says a write put the usage rows in and failed only on
// their billing lines; the transaction was rolled back, so the usage rows
// are not in the database either — they are to be written again, alone.
type LinesWriteError struct{ Cause error }

func (e *LinesWriteError) Error() string { return "billing lines: " + e.Cause.Error() }
func (e *LinesWriteError) Unwrap() error { return e.Cause }

// One statement carries at most BillingLinesChunk lines. What is left over
// is cut to multiples of billingLinesStep plus a tail under it, so that the
// statement shapes — one per distinct row count in a multi-values insert —
// stay few: the runtime keeps a prepared statement per shape.
const (
	// BillingLinesChunk is the most lines one statement carries.
	BillingLinesChunk = 500
	billingLinesStep  = 50
)

// BillingLinesEnabled reports whether this repo writes billing lines: the
// table is there and no write has found it gone. The table is looked for
// once, on the first write that has lines to record. A database without the
// table — a test's in-memory schema that never declared it — is left on the
// path every write took before the lines existed.
func (r *UsageLogRepo) BillingLinesEnabled() bool {
	r.linesOnce.Do(func() {
		r.linesTable = r.db.Migrator().HasTable(&model.UsageBillingLine{})
	})
	return r.linesTable && !r.linesOff.Load()
}

// DisableBillingLines stops this repo from writing billing lines.
func (r *UsageLogRepo) DisableBillingLines() { r.linesOff.Store(true) }

// IsMissingTable reports whether err is the database saying the table is not
// there: PostgreSQL's undefined_table, or SQLite's wording.
func IsMissingTable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42P01"
	}
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// CreateWithLines writes one usage row and its billing lines in one
// transaction. The usage row is inserted the way Create inserts it.
func (r *UsageLogRepo) CreateWithLines(ctx context.Context, log *model.UsageLog, lines []*model.UsageBillingLine) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		tx = inLinesTx(tx)
		if err := createUsage(tx, log); err != nil {
			return err
		}
		if err := insertBillingLines(tx, lines); err != nil {
			return &LinesWriteError{Cause: err}
		}
		return nil
	})
}

// CreateBatchWithLines is CreateWithLines for rows written together: the
// usage rows the way CreateBatch writes them (one multi-values statement per
// idempotence group), then the lines, one commit for all of it.
func (r *UsageLogRepo) CreateBatchWithLines(ctx context.Context, logs []*model.UsageLog, lines []*model.UsageBillingLine) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		tx = inLinesTx(tx)
		if err := r.createBatch(tx, logs); err != nil {
			return err
		}
		if err := insertBillingLines(tx, lines); err != nil {
			return &LinesWriteError{Cause: err}
		}
		return nil
	})
}

// inLinesTx is tx without GORM's per-write transaction: inside the one
// transaction that writes the rows and their lines, every statement would
// otherwise nest a savepoint of its own.
func inLinesTx(tx *gorm.DB) *gorm.DB {
	return tx.Session(&gorm.Session{SkipDefaultTransaction: true})
}

// insertBillingLines writes the lines in statements of bounded shape. A line
// of an event that is already stored conflicts on the primary key and is
// skipped, as its usage row is: no index is named (see idempotentConflict).
func insertBillingLines(db *gorm.DB, lines []*model.UsageBillingLine) error {
	for start := 0; start < len(lines); {
		n := len(lines) - start
		switch {
		case n >= BillingLinesChunk:
			n = BillingLinesChunk
		case n >= billingLinesStep:
			n -= n % billingLinesStep
		}
		if err := insertLineChunk(db, lines[start:start+n]); err != nil {
			return err
		}
		start += n
	}
	return nil
}

func insertLineChunk(db *gorm.DB, chunk []*model.UsageBillingLine) error {
	onConflict := clause.OnConflict{DoNothing: true}
	if db.Dialector.Name() != "sqlite" {
		return db.Clauses(onConflict).CreateInBatches(chunk, len(chunk)).Error
	}
	// SQLite: single-row inserts (see insertBatch for the multi-values trap),
	// already inside the caller's transaction.
	for _, l := range chunk {
		if err := db.Clauses(onConflict).Create(l).Error; err != nil {
			return err
		}
	}
	return nil
}
