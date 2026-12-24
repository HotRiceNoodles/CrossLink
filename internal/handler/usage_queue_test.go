package handler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/worker"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The queue that writes piled-up billing rows together. Each test installs
// its own pool, so none is parallel: UsageWorkers and usageSpool are package
// state.

// queueLogger is a usage service that records how each row reached it.
type queueLogger struct {
	mu          sync.Mutex
	together    [][]*service.UsageEntry
	alone       []*service.UsageEntry
	refuseBatch bool
	refuseAlone bool
	delay       time.Duration
}

func (l *queueLogger) LogBatchChecked(ctx context.Context, entries []*service.UsageEntry) error {
	l.mu.Lock()
	l.together = append(l.together, entries)
	refused, delay := l.refuseBatch, l.delay
	l.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if refused {
		return errors.New("statement refused")
	}
	return nil
}

func (l *queueLogger) LogChecked(ctx context.Context, entry *service.UsageEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.alone = append(l.alone, entry)
	if l.refuseAlone {
		return errors.New("db down")
	}
	return nil
}

func (l *queueLogger) setRefused(together, alone bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refuseBatch, l.refuseAlone = together, alone
}

// batchSizes is how many rows each statement together carried.
func (l *queueLogger) batchSizes() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	sizes := make([]int, len(l.together))
	for i, b := range l.together {
		sizes[i] = len(b)
	}
	return sizes
}

// aloneIDs lists the rows written one by one, in order.
func (l *queueLogger) aloneIDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := make([]string, len(l.alone))
	for i, e := range l.alone {
		ids[i] = e.EventID
	}
	return ids
}

// everyID lists every row the logger was handed, however it was written.
func (l *queueLogger) everyID() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ids []string
	for _, b := range l.together {
		for _, e := range b {
			ids = append(ids, e.EventID)
		}
	}
	for _, e := range l.alone {
		ids = append(ids, e.EventID)
	}
	return ids
}

func installUsagePool(t *testing.T, workers, queueSize int) {
	t.Helper()
	old := UsageWorkers
	UsageWorkers = worker.NewPool("usage", workers, queueSize, 0)
	t.Cleanup(func() {
		UsageWorkers = old
		// A row left in the queue would be written by a later test's flush,
		// or by no one. It is this test that lost it: say so here, and take
		// it out so the later test does not fail for it.
		usageQueue.mu.Lock()
		left := len(usageQueue.rows)
		usageQueue.rows = nil
		usageQueue.mu.Unlock()
		if left != 0 {
			t.Errorf("%d row(s) left in the usage queue", left)
		}
	})
}

// holdUsagePool installs a one-worker pool and keeps that worker busy until
// the returned channel is closed, so rows queue up behind it. It returns once
// the worker is busy: until then its queue has one place less.
func holdUsagePool(t *testing.T, queueSize int) chan struct{} {
	t.Helper()
	installUsagePool(t, 1, queueSize)
	release, held := make(chan struct{}), make(chan struct{})
	UsageWorkers.Submit(func() { close(held); <-release })
	<-held
	return release
}

// drainUsagePool waits until every trigger the pool accepted has run.
func drainUsagePool(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	UsageWorkers.Shutdown(ctx)
}

func armUsageSpool(t *testing.T) *UsageSpool {
	t.Helper()
	spool := NewUsageSpool(t.TempDir(), 8<<20)
	t.Cleanup(spool.Close)
	SetUsageSpool(spool)
	t.Cleanup(func() { SetUsageSpool(nil) })
	return spool
}

func queuedUsageRows(prefix string, n int) []*service.UsageEntry {
	entries := make([]*service.UsageEntry, n)
	for i := range entries {
		entries[i] = &service.UsageEntry{EventID: fmt.Sprintf("%s-%d", prefix, i)}
	}
	return entries
}

func replayThrough(lg *queueLogger) func(entries []*service.UsageEntry) error {
	return func(entries []*service.UsageEntry) error {
		return lg.LogBatchChecked(context.Background(), entries)
	}
}

func assertUsageQueueEmpty(t *testing.T) {
	t.Helper()
	usageQueue.mu.Lock()
	defer usageQueue.mu.Unlock()
	if len(usageQueue.rows) != 0 {
		t.Fatalf("%d row(s) left in the usage queue", len(usageQueue.rows))
	}
}

// Rows that pile up behind a busy worker leave it in one statement, in the
// order they arrived, and each is acked in the WAL.
func TestUsageQueue_RowsThatPiledUpAreWrittenTogether(t *testing.T) {
	spool := armUsageSpool(t)
	release := holdUsagePool(t, 10)
	lg := &queueLogger{}
	batched := testutil.ToFloat64(usageRowsBatchedTotal)

	for _, e := range queuedUsageRows("q", 5) {
		submitUsageEntryFunc(lg, e, nil)
	}
	if got := spool.Pending(); got != 5 {
		t.Fatalf("WAL holds %d rows, want 5", got)
	}
	if written := lg.everyID(); len(written) != 0 {
		t.Fatalf("rows written while the only worker was held: %v", written)
	}

	close(release)
	drainUsagePool(t)

	sizes, ids := lg.batchSizes(), lg.everyID()
	if len(sizes) != 1 || sizes[0] != 5 {
		t.Fatalf("statements together = %v, want one statement with 5 rows", sizes)
	}
	for i, id := range ids {
		if want := fmt.Sprintf("q-%d", i); id != want {
			t.Fatalf("row %d of the statement is %q, want %q: the rows must keep their order", i, id, want)
		}
	}
	if alone := lg.aloneIDs(); len(alone) != 0 {
		t.Fatalf("rows written one by one: %v, want none", alone)
	}
	if got := testutil.ToFloat64(usageRowsBatchedTotal) - batched; got != 5 {
		t.Fatalf("batched counter delta = %v, want 5", got)
	}
	spool.Compact()
	if got := spool.Pending(); got != 0 {
		t.Fatalf("%d row(s) still in the WAL after the write: the rows were not acked", got)
	}
	assertUsageQueueEmpty(t)
}

// A row that arrives at an idle pool is the only one waiting: it is written
// at once, on its own, exactly as before the queue existed.
func TestUsageQueue_LoneRowIsWrittenAtOnce(t *testing.T) {
	installUsagePool(t, 1, 10)
	lg := &queueLogger{}
	batched := testutil.ToFloat64(usageRowsBatchedTotal)

	submitUsageEntryFunc(lg, &service.UsageEntry{EventID: "lone"}, nil)
	drainUsagePool(t)

	if alone := lg.aloneIDs(); len(alone) != 1 || alone[0] != "lone" {
		t.Fatalf("rows written one by one = %v, want exactly the lone row", alone)
	}
	if sizes := lg.batchSizes(); len(sizes) != 0 {
		t.Fatalf("statements together = %v, want none", sizes)
	}
	if got := testutil.ToFloat64(usageRowsBatchedTotal) - batched; got != 0 {
		t.Fatalf("batched counter delta = %v, want 0", got)
	}
	assertUsageQueueEmpty(t)
}

// Under concurrency — several workers, several submitters, slow writes —
// every row is written exactly once and none is left waiting: a trigger only
// stops once its own row is written, so no row can outlive its trigger.
func TestUsageQueue_EveryRowIsWrittenExactlyOnce(t *testing.T) {
	installUsagePool(t, 3, 5000)
	lg := &queueLogger{delay: time.Millisecond}

	const submitters, perSubmitter = 4, 250
	var wg sync.WaitGroup
	for s := 0; s < submitters; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for _, e := range queuedUsageRows(fmt.Sprintf("c%d-", s), perSubmitter) {
				submitUsageEntryFunc(lg, e, nil)
			}
		}(s)
	}
	wg.Wait()
	drainUsagePool(t)

	seen := map[string]int{}
	for _, id := range lg.everyID() {
		seen[id]++
	}
	if len(seen) != submitters*perSubmitter {
		t.Fatalf("%d distinct rows written, want %d", len(seen), submitters*perSubmitter)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("row %s written %d times", id, n)
		}
	}
	assertUsageQueueEmpty(t)
}

// A trigger keeps writing until its own row is written. Workers reach
// triggers in any order, so the trigger of the LAST of 401 queued rows may
// well run first: two statements of 200 do not reach it, and after them no
// other trigger is left to write it — the trigger itself has to go on.
func TestUsageQueue_ATriggerKeepsWritingUntilItsOwnRowIsWritten(t *testing.T) {
	lg := &queueLogger{}
	var last int64
	for _, e := range queuedUsageRows("t", 401) {
		id := usageQueueSeq.Add(1)
		last = id
		usageQueue.add(usageRow{id: id, log: lg, entry: e})
	}

	flushUsageRow(last)

	sizes, ids, alone := lg.batchSizes(), lg.everyID(), lg.aloneIDs()
	if fmt.Sprint(sizes) != "[200 200]" || len(ids) != 401 || len(alone) != 1 || alone[0] != "t-400" {
		t.Fatalf("statements together = %v, rows written one by one = %v, %d rows in all; want 200 and 200 together, then the last row alone: all 401 rows", sizes, alone, len(ids))
	}
	assertUsageQueueEmpty(t)
}

// Rows of two usage services are never written in one statement.
func TestUsageQueue_RowsOfDifferentServicesAreWrittenAlone(t *testing.T) {
	release := holdUsagePool(t, 10)
	first, second := &queueLogger{}, &queueLogger{}
	for _, e := range queuedUsageRows("a", 3) {
		submitUsageEntryFunc(first, e, nil)
		submitUsageEntryFunc(second, e, nil)
	}
	close(release)
	drainUsagePool(t)

	for _, lg := range []*queueLogger{first, second} {
		if sizes := lg.batchSizes(); len(sizes) != 0 {
			t.Fatalf("statements together = %v, want none", sizes)
		}
		if alone := lg.aloneIDs(); len(alone) != 3 {
			t.Fatalf("rows written one by one = %d, want 3", len(alone))
		}
	}
	assertUsageQueueEmpty(t)
}

// When the database refuses the statement, the rows are written one by one:
// a single bad row fails alone instead of taking the others with it.
func TestUsageQueue_RefusedStatementWritesRowsOneByOne(t *testing.T) {
	spool := armUsageSpool(t)
	release := holdUsagePool(t, 10)
	lg := &queueLogger{refuseBatch: true}
	for _, e := range queuedUsageRows("r", 5) {
		submitUsageEntryFunc(lg, e, nil)
	}
	close(release)
	drainUsagePool(t)

	if sizes, alone := lg.batchSizes(), lg.aloneIDs(); len(sizes) != 1 || sizes[0] != 5 || len(alone) != 5 {
		t.Fatalf("statements together = %v, rows written one by one = %d; want the one refused statement, then all 5 rows alone", sizes, len(alone))
	}
	spool.Compact()
	if got := spool.Pending(); got != 0 {
		t.Fatalf("%d row(s) still in the WAL: rows written one by one were not acked", got)
	}
	assertUsageQueueEmpty(t)
}

// The database is down: after a few rows in a row fail on their own, the rest
// are not tried one by one (each attempt can wait out the whole write
// timeout). They are in the WAL, and the replay writes them once it is back.
func TestUsageQueue_OutageLeavesTheRestToReplay(t *testing.T) {
	spool := armUsageSpool(t)
	release := holdUsagePool(t, 10)
	lg := &queueLogger{refuseBatch: true, refuseAlone: true}
	lost := testutil.ToFloat64(usageRowsLostTotal)
	for _, e := range queuedUsageRows("o", 6) {
		submitUsageEntryFunc(lg, e, nil)
	}
	close(release)
	drainUsagePool(t)

	if alone := lg.aloneIDs(); len(alone) != usageQueueGiveUp {
		t.Fatalf("rows tried one by one = %d (%v), want %d", len(alone), alone, usageQueueGiveUp)
	}
	if got := testutil.ToFloat64(usageRowsLostTotal) - lost; got != 0 {
		t.Fatalf("lost counter delta = %v, want 0: the rows are in the WAL", got)
	}
	spool.Compact()
	if got := spool.Pending(); got != 6 {
		t.Fatalf("WAL holds %d rows after the outage, want 6", got)
	}

	// The database is back: the replay writes them all.
	lg.setRefused(false, false)
	if flushed := spool.Replay(replayThrough(lg), 200); flushed != 6 {
		t.Fatalf("replay wrote %d rows, want 6", flushed)
	}
	spool.Compact()
	if got := spool.Pending(); got != 0 {
		t.Fatalf("%d row(s) still in the WAL after the replay", got)
	}
	assertUsageQueueEmpty(t)
}

// The same outage without the WAL behind the rows: nothing else holds them,
// so every one is still tried, and each failure is a counted loss.
func TestUsageQueue_OutageTriesEveryRowWithoutWAL(t *testing.T) {
	release := holdUsagePool(t, 10)
	lg := &queueLogger{refuseBatch: true, refuseAlone: true}
	lost := testutil.ToFloat64(usageRowsLostTotal)
	for _, e := range queuedUsageRows("n", 6) {
		submitUsageEntryFunc(lg, e, nil) // no spool armed: the WAL holds nothing
	}
	close(release)
	drainUsagePool(t)

	if alone := lg.aloneIDs(); len(alone) != 6 {
		t.Fatalf("rows tried one by one = %d (%v), want all 6", len(alone), alone)
	}
	if got := testutil.ToFloat64(usageRowsLostTotal) - lost; got != 6 {
		t.Fatalf("lost counter delta = %v, want 6", got)
	}
	assertUsageQueueEmpty(t)
}

// A pool too full to take the row's trigger hands the row to the WAL, as it
// always has: the row is not written now, and the replay owns it.
func TestUsageQueue_FullPoolHandsTheRowToTheReplay(t *testing.T) {
	spool := armUsageSpool(t)
	release := holdUsagePool(t, 1) // room for one trigger
	lg := &queueLogger{}

	submitUsageEntryFunc(lg, &service.UsageEntry{EventID: "first"}, nil)
	submitUsageEntryFunc(lg, &service.UsageEntry{EventID: "second"}, nil) // no room for its trigger
	if got := spool.Pending(); got != 2 {
		t.Fatalf("WAL holds %d rows, want 2", got)
	}

	close(release)
	drainUsagePool(t)
	if ids := lg.everyID(); len(ids) != 1 || ids[0] != "first" {
		t.Fatalf("rows written by the pool = %v, want only the first", ids)
	}
	spool.Compact()
	if got := spool.Pending(); got != 1 {
		t.Fatalf("%d row(s) in the WAL, want the second one", got)
	}
	if flushed := spool.Replay(replayThrough(lg), 200); flushed != 1 {
		t.Fatalf("replay wrote %d rows, want the second one", flushed)
	}
	spool.Compact()
	if got := spool.Pending(); got != 0 {
		t.Fatalf("%d row(s) still in the WAL after the replay", got)
	}
	assertUsageQueueEmpty(t)
}

// The same full pool without a WAL: the row is written on the spot by the
// caller, as the last resort.
func TestUsageQueue_FullPoolWritesTheRowAtOnceWithoutWAL(t *testing.T) {
	release := holdUsagePool(t, 1)
	lg := &queueLogger{}

	submitUsageEntryFunc(lg, &service.UsageEntry{EventID: "first"}, nil)
	submitUsageEntryFunc(lg, &service.UsageEntry{EventID: "second"}, nil)

	// The worker is still held: the second row can only have been written by
	// the caller.
	if alone := lg.aloneIDs(); len(alone) != 1 || alone[0] != "second" {
		t.Fatalf("rows written one by one = %v, want the second one, written on the spot", alone)
	}
	close(release)
	drainUsagePool(t)
	if ids := lg.everyID(); len(ids) != 2 {
		t.Fatalf("rows written = %v, want both", ids)
	}
	assertUsageQueueEmpty(t)
}

// Above a handful of rows a flush takes a round count: every distinct row
// count is a distinct statement for the runtime pool to keep prepared. A
// withdrawn row leaves the order of the others as it was.
func TestUsageQueue_TakeRoundsTheCountAndWithdrawKeepsOrder(t *testing.T) {
	var q usageRowQueue
	add := func(n int) {
		for i := 0; i < n; i++ {
			q.add(usageRow{id: int64(i + 1)})
		}
	}
	take := func() int { return len(q.take(usageQueueFlush)) }

	add(37)
	if got := take(); got != 32 {
		t.Fatalf("took %d of 37 rows, want 32", got)
	}
	if got := take(); got != 5 {
		t.Fatalf("took %d of the last 5 rows, want 5: a handful is taken as it is", got)
	}
	if got := take(); got != 0 {
		t.Fatalf("took %d rows from an empty queue", got)
	}
	add(250)
	if got := take(); got != usageQueueFlush {
		t.Fatalf("took %d of 250 rows, want %d", got, usageQueueFlush)
	}
	if got := take(); got != 48 {
		t.Fatalf("took %d of the last 50 rows, want 48", got)
	}
	if got := take(); got != 2 {
		t.Fatalf("took %d of the last 2 rows, want 2", got)
	}

	add(3)
	if !q.withdraw(2) {
		t.Fatal("withdrawing a queued row was refused")
	}
	if q.holds(2) || !q.holds(1) || !q.holds(3) {
		t.Fatal("withdrawing the middle row must leave the other two")
	}
	rows := q.take(usageQueueFlush)
	if len(rows) != 2 || rows[0].id != 1 || rows[1].id != 3 {
		t.Fatalf("rows left after a withdrawal = %v, want 1 then 3", rows)
	}
	if q.withdraw(1) || q.withdraw(9) {
		t.Fatal("withdrawing a row that is not queued must be refused")
	}
}

// recordingService is the real usage service behind a note of every write.
type recordingService struct {
	*service.UsageService
	mu    sync.Mutex
	sizes []int
	alone int
}

func (r *recordingService) LogBatchChecked(ctx context.Context, entries []*service.UsageEntry) error {
	err := r.UsageService.LogBatchChecked(ctx, entries)
	r.mu.Lock()
	r.sizes = append(r.sizes, len(entries))
	r.mu.Unlock()
	return err
}

func (r *recordingService) LogChecked(ctx context.Context, entry *service.UsageEntry) error {
	r.mu.Lock()
	r.alone++
	r.mu.Unlock()
	return r.UsageService.LogChecked(ctx, entry)
}

func (r *recordingService) statements() (sizes []int, alone int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.sizes...), r.alone
}

// Through the real usage service and repository: rows queued behind a busy
// worker all reach the database, in whole statements — the largest first, the
// remainder rounded, the last few as they are — and leave the WAL.
func TestUsageQueue_RealServiceStoresEveryQueuedRow(t *testing.T) {
	db := newUsageDB(t)
	svc := &recordingService{UsageService: db.svc}
	spool := armUsageSpool(t)
	release := holdUsagePool(t, 1000)
	batched := testutil.ToFloat64(usageRowsBatchedTotal)

	const n = 250
	for i := 0; i < n; i++ {
		e := &service.UsageEntry{EventID: uuid.NewString(), RouteType: "openai", OutputTokens: 1}
		submitUsageEntryFunc(svc, e, nil)
	}
	if got := spool.Pending(); got != n {
		t.Fatalf("WAL holds %d rows, want %d", got, n)
	}
	close(release)
	drainUsagePool(t)

	rows, tokens := db.count(t)
	if rows != n || tokens != n {
		t.Fatalf("database holds %d rows / %d tokens, want %d / %d", rows, tokens, n, n)
	}
	sizes, alone := svc.statements()
	if fmt.Sprint(sizes) != "[200 48 2]" || alone != 0 {
		t.Fatalf("statements = %v rows, %d written alone; want 200, 48 and 2 rows, none alone", sizes, alone)
	}
	if got := testutil.ToFloat64(usageRowsBatchedTotal) - batched; got != n {
		t.Fatalf("batched counter delta = %v, want %d: every row went into a statement together", got, n)
	}
	spool.Compact()
	if got := spool.Pending(); got != 0 {
		t.Fatalf("%d row(s) still in the WAL after the write", got)
	}
	assertUsageQueueEmpty(t)
}

// Through the real usage service with several workers and submitters at once:
// every row reaches the database exactly once, most of them in statements
// together, and the WAL drains.
func TestUsageQueue_RealServiceUnderConcurrency(t *testing.T) {
	db := newUsageDB(t)
	spool := armUsageSpool(t)
	installUsagePool(t, 4, 5000)
	batched := testutil.ToFloat64(usageRowsBatchedTotal)

	const submitters, perSubmitter = 4, 250
	var wg sync.WaitGroup
	for s := 0; s < submitters; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perSubmitter; i++ {
				e := &service.UsageEntry{EventID: uuid.NewString(), RouteType: "openai", OutputTokens: 1}
				submitUsageEntryFunc(db.svc, e, nil)
			}
		}()
	}
	wg.Wait()
	drainUsagePool(t)

	var rows, distinct int64
	if err := db.gorm.Model(&model.UsageLog{}).Count(&rows).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if err := db.gorm.Model(&model.UsageLog{}).Select("COUNT(DISTINCT event_id)").Scan(&distinct).Error; err != nil {
		t.Fatalf("distinct: %v", err)
	}
	if rows != submitters*perSubmitter || distinct != submitters*perSubmitter {
		t.Fatalf("database holds %d rows (%d distinct), want %d: rows were lost or written twice", rows, distinct, submitters*perSubmitter)
	}
	if got := testutil.ToFloat64(usageRowsBatchedTotal) - batched; got == 0 {
		t.Fatal("no row was written together with another")
	}
	spool.Compact()
	if got := spool.Pending(); got != 0 {
		t.Fatalf("%d row(s) still in the WAL after the writes", got)
	}
	assertUsageQueueEmpty(t)
}
