package handler

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/crosslink/internal/billingintegrity"
	"github.com/crosslink/internal/service"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Billing rows that pile up behind a busy pool are written together.
//
// Each row used to be one pool task doing its own INSERT: one commit — and so
// one flush of the database's own write-ahead log — per row. Fifteen workers
// meant at most fifteen commits in flight, which on a slow disk (70–140ms per
// commit, measured through the gateway; see UsageLogRepo.CreateBatch) is
// about 150 rows a second. Past that, rows sat in the usage WAL until the
// 30-second replay wrote them 200 at a time.
//
// Now a row goes into a queue and its pool task only triggers a flush.
// Whichever worker runs a trigger takes the rows waiting in the queue at that
// moment and writes them in one statement, as a replay round does. A row that
// arrives at an idle pool is the only one waiting and is written at once, on
// its own, exactly as before: nothing ever waits for a batch to fill up.
//
// What a row can count on is unchanged. It is in the WAL before it is queued.
// It leaves the WAL only once its row is committed (here by the Ack after the
// statement, or by the replay). A statement refused by the database leaves
// every row in it unacknowledged, and the rows are then written one by one
// through the same path a lone row takes — so a row that fails is lost,
// emergency-held or left to the replay exactly as it would have been alone.

// usageRowsBatchedTotal counts billing rows written together with other rows
// in one statement. Next to cl_usage_spool_replayed_total it shows how much
// of the write volume the pool absorbed itself.
var usageRowsBatchedTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "cl_usage_rows_batched_total",
	Help: "Usage billing rows written together with other rows in one statement (rows that piled up behind a busy pool).",
})

const (
	// usageQueueFlush is how many waiting rows one flush writes in one
	// statement: the size of a WAL replay round.
	usageQueueFlush = 200

	// usageQueueGiveUp is how many rows in a row may fail on their own, after
	// their statement together was refused, before the rest are left to the
	// replay.
	usageQueueGiveUp = 3
)

// usageQueueLogger is what the usage service offers the queue: rows written
// together go through LogBatchChecked, a row written alone through LogChecked.
type usageQueueLogger interface {
	usageEntryLogger
	LogBatchChecked(ctx context.Context, entries []*service.UsageEntry) error
}

// usageRow is one billing row between its WAL write and its database write.
type usageRow struct {
	id      int64
	log     usageQueueLogger
	entry   *service.UsageEntry
	walHeld bool
}

// usageQueueSeq numbers rows as they are queued, so a trigger can recognise
// its own row without holding a pointer into the queue.
var usageQueueSeq atomic.Int64

// usageQueue holds the rows whose trigger the pool has taken but that no flush
// has picked up yet. A row is in it from just before its trigger is offered
// until a flush takes it (or the offer is refused and it is withdrawn).
var usageQueue usageRowQueue

type usageRowQueue struct {
	mu   sync.Mutex
	rows []usageRow
}

func (q *usageRowQueue) add(r usageRow) {
	q.mu.Lock()
	q.rows = append(q.rows, r)
	q.mu.Unlock()
}

// withdraw takes the row with that id back out. false means a flush has
// already picked it up — as good as written.
func (q *usageRowQueue) withdraw(id int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.rows {
		if q.rows[i].id == id {
			copy(q.rows[i:], q.rows[i+1:])
			q.rows[len(q.rows)-1] = usageRow{}
			q.rows = q.rows[:len(q.rows)-1]
			if len(q.rows) == 0 {
				q.rows = nil
			}
			return true
		}
	}
	return false
}

func (q *usageRowQueue) holds(id int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.rows {
		if q.rows[i].id == id {
			return true
		}
	}
	return false
}

// take hands the oldest rows, at most max, to one flush and forgets them.
// Above a handful of rows the count is rounded down to a multiple of eight:
// the runtime pool keeps a prepared statement per statement shape, and every
// distinct row count is a distinct shape.
func (q *usageRowQueue) take(max int) []usageRow {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := len(q.rows)
	if n > max {
		n = max
	}
	if n > 8 {
		n -= n % 8
	}
	if n == 0 {
		return nil
	}
	rows := make([]usageRow, n)
	copy(rows, q.rows[:n])
	q.rows = q.rows[n:]
	if len(q.rows) == 0 {
		q.rows = nil
	}
	return rows
}

// submitUsageQueued queues a billing row and arms its flush trigger.
//
// The row is queued before its trigger is offered, because a trigger flushes
// whatever is waiting: a row can only be picked up by a trigger that runs
// after the row is there. When the pool cannot take the trigger the row is
// withdrawn again — unless a flush has already picked it up, which leaves it
// written — and what happens next is what happens to any row the pool is full
// for.
func submitUsageQueued(log usageQueueLogger, entry *service.UsageEntry, walHeld bool) {
	row := usageRow{id: usageQueueSeq.Add(1), log: log, entry: entry, walHeld: walHeld}
	usageQueue.add(row)
	if UsageWorkers.TrySubmit(func() { flushUsageRow(row.id) }) {
		return
	}
	if usageQueue.withdraw(row.id) && !walHeld {
		runUsageTask(log, entry, walHeld) // no WAL (disabled): synchronous attempt is the last resort
	}
	// Otherwise the WAL holds the event: the pool is saturated, replay owns it.
}

// flushUsageRow is the trigger of the row with that id. It keeps writing what
// the queue hands it until that row has been written — by itself, or by
// another trigger that ran first. So a row is never left waiting without a
// trigger of its own still to come, and a trigger never writes more than the
// rows that lie ahead of its own.
func flushUsageRow(id int64) {
	for usageQueue.holds(id) {
		rows := usageQueue.take(usageQueueFlush)
		if len(rows) == 0 {
			return
		}
		writeUsageRows(rows)
	}
}

// writeUsageRows stores rows that were waiting together, in one statement when
// they come from one usage service, and then treats each as stored.
func writeUsageRows(rows []usageRow) {
	if len(rows) == 1 {
		runUsageTask(rows[0].log, rows[0].entry, rows[0].walHeld)
		return
	}
	log, together := rows[0].log, true
	for _, r := range rows[1:] {
		if r.log != log {
			together = false
			break
		}
	}
	if together {
		entries := make([]*service.UsageEntry, len(rows))
		for i := range rows {
			entries[i] = rows[i].entry
		}
		ctx, cancel := context.WithTimeout(context.Background(), usageWriteTimeout)
		err := log.LogBatchChecked(ctx, entries)
		cancel()
		if err == nil {
			usageRowsBatchedTotal.Add(float64(len(rows)))
			for i := range rows {
				usageSpool.Ack(rows[i].entry.EventID)
				billingintegrity.ReportDurableSuccess()
			}
			return
		}
		slog.Warn("usage rows could not be written together; writing them one by one",
			"rows", len(rows), "error", err)
	}

	// One by one: this is where a bad row fails alone, and where a row without
	// the WAL behind it is emergency-held or counted lost.
	failed, left := 0, 0
	for i := range rows {
		if failed >= usageQueueGiveUp && rows[i].walHeld {
			left++
			continue
		}
		if runUsageTask(rows[i].log, rows[i].entry, rows[i].walHeld) {
			failed = 0
		} else {
			failed++
		}
	}
	if left > 0 {
		// The database is down, not one row bad: each attempt can wait out the
		// whole write timeout, and these rows are in the WAL either way.
		slog.Warn("usage db write failed for several rows in a row; the rest stay in the WAL for replay",
			"rows", len(rows), "left_to_replay", left)
	}
}
