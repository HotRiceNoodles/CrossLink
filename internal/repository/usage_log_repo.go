package repository

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type UsageLogRepo struct {
	db *gorm.DB
	// linesOnce/linesTable say once per repo whether the billing-lines table
	// is there (BillingLinesEnabled); linesOff is set when a write found it
	// gone after all (DisableBillingLines).
	linesOnce  sync.Once
	linesTable bool
	linesOff   atomic.Bool
}

func NewUsageLogRepo(db *gorm.DB) *UsageLogRepo {
	return &UsageLogRepo{db: db}
}

func (r *UsageLogRepo) baseQuery(orgID int64) *gorm.DB {
	q := r.db.Model(&model.UsageLog{})
	if orgID != 0 {
		q = q.Where("org_id = ?", orgID)
	}
	return q
}

// SumProjectTokens returns the tokens (input + output) the ledger holds for a
// project since a point in time. The project token quota rebuilds a lost
// counter from it, so the read is bounded by the context the caller passes.
func (r *UsageLogRepo) SumProjectTokens(ctx context.Context, projectID int64, since time.Time) (int64, error) {
	var tokens int64
	err := r.db.WithContext(ctx).Model(&model.UsageLog{}).
		Select("COALESCE(SUM(input_tokens + output_tokens), 0)").
		Where("project_id = ? AND created_at >= ?", projectID, since).
		Scan(&tokens).Error
	return tokens, err
}

func (r *UsageLogRepo) Create(ctx context.Context, log *model.UsageLog) error {
	return createUsage(r.db.WithContext(ctx), log)
}

// createUsage is Create on a handle: the pool's, or a transaction's
// (CreateWithLines).
func createUsage(db *gorm.DB, log *model.UsageLog) error {
	if log.EventID != nil && *log.EventID != "" {
		// Idempotent billing insert (F34): a replay of an already-committed
		// event collides on the unique event index. DoNothing makes the
		// duplicate a silent no-op (no error, RowsAffected 0) — the row is
		// durably present either way, which is exactly the ack semantics the
		// spool replay needs. This row is the ONLY accounting side effect of
		// a usage event; budget figures are derived from usage_logs, so
		// suppressing the duplicate suppresses the whole side effect.
		//
		// No index is named (see idempotentConflict).
		return db.Clauses(idempotentConflict).Create(log).Error
	}
	return db.Create(log).Error
}

// idempotentConflict makes an insert of an event that is already stored a
// no-op. It names no index on purpose: on a plain usage_logs the unique
// index is (event_id), on a partitioned one — what PostgreSQL installs are,
// see internal/usagepart — it has to be (event_id, created_at). ON CONFLICT
// DO NOTHING matches either.
var idempotentConflict = clause.OnConflict{DoNothing: true}

// StoredEventIDs reports which of the event ids already have a row. It is
// for events that carry no time of their own: on a partitioned usage_logs
// their key is (event_id, created_at), so an insert alone cannot tell a
// replay from a new event.
func (r *UsageLogRepo) StoredEventIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	stored := map[string]bool{}
	if len(ids) == 0 {
		return stored, nil
	}
	var found []string
	err := r.db.WithContext(ctx).Model(&model.UsageLog{}).
		Where("event_id IN ?", ids).Pluck("event_id", &found).Error
	if err != nil {
		return nil, err
	}
	for _, id := range found {
		stored[id] = true
	}
	return stored, nil
}

// CreateBatch inserts a set of rows in ONE multi-values statement: a WAL
// replay round, or billing rows that piled up behind a busy usage pool
// (handler/usage_queue.go). Per-row Create commits one transaction per row —
// under real load that is one fsync round trip per row (~70-140ms measured
// through the gateway), capping drain at ~10 rows/s; batching amortizes the
// commit so a 200-row set costs one round trip. Rows without event_id
// (legacy) mint their UUID in buildUsageLog; conflict-noop rows are durably
// present, so the batch is all-or-nothing for ack purposes.
func (r *UsageLogRepo) CreateBatch(ctx context.Context, logs []*model.UsageLog) error {
	return r.createBatch(r.db.WithContext(ctx), logs)
}

// createBatch is CreateBatch on a handle: the pool's, or a transaction's
// (CreateBatchWithLines).
func (r *UsageLogRepo) createBatch(db *gorm.DB, logs []*model.UsageLog) error {
	if len(logs) == 0 {
		return nil
	}
	withIDs, withoutIDs := 0, 0
	for _, l := range logs {
		if l.EventID != nil && *l.EventID != "" {
			withIDs++
		} else {
			withoutIDs++
		}
	}
	if withoutIDs > 0 {
		// Mixed batch: GORM applies the ON CONFLICT clause per statement; run
		// the two groups separately to keep legacy rows on the plain path.
		if withIDs > 0 {
			ids := make([]*model.UsageLog, 0, withIDs)
			for _, l := range logs {
				if l.EventID != nil && *l.EventID != "" {
					ids = append(ids, l)
				}
			}
			if err := insertBatch(db, ids, true); err != nil {
				return err
			}
		}
		legacy := make([]*model.UsageLog, 0, withoutIDs)
		for _, l := range logs {
			if l.EventID == nil || *l.EventID == "" {
				legacy = append(legacy, l)
			}
		}
		return insertBatch(db, legacy, false)
	}
	return insertBatch(db, logs, true)
}

// insertBatch writes one statement's worth of rows; idempotent rows carry ON CONFLICT DO NOTHING.
// SQLite takes them as single-row inserts inside one transaction: in a multi-values statement
// GORM puts a bare DEFAULT wherever a row lacks a value that another row of the batch carries in
// a defaulted column, and SQLite rejects that ("near DEFAULT: syntax error") — a replay round that
// mixed rows with and without upstream_status then stayed in the spill for good. One commit either
// way, which is what the batching is for.
func insertBatch(db *gorm.DB, logs []*model.UsageLog, idempotent bool) error {
	onConflict := idempotentConflict
	if db.Dialector.Name() != "sqlite" {
		if idempotent {
			db = db.Clauses(onConflict)
		}
		return db.CreateInBatches(logs, len(logs)).Error
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, l := range logs {
			q := tx
			if idempotent {
				q = q.Clauses(onConflict)
			}
			if err := q.Create(l).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
