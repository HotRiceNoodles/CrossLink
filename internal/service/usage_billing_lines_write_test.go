package service

import (
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/glebarez/sqlite"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The write path: a usage row and its billing lines go in together, a row
// without lines takes the old path, and the lines can never keep a billing
// row out.

var linesDBSeq atomic.Int64

// linesSQLite hands out an in-memory SQLite database with usage_logs and —
// with lines — the billing-lines table.
func linesSQLite(t *testing.T, lines bool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:usage_lines_%d?mode=memory&cache=shared", linesDBSeq.Add(1))),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	if lines {
		require.NoError(t, db.AutoMigrate(&model.UsageBillingLine{}))
	}
	return db
}

func ledgerRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw("SELECT count(*) FROM "+table).Scan(&n).Error)
	return n
}

// tokenEntry is a request charged for tokens, cache-priced, the way the
// handlers submit it.
func tokenEntry(id string) *UsageEntry {
	entry := &UsageEntry{
		EventID: id, RouteType: "openai", ModelRequested: "m", ModelUsed: "m-used", StatusCode: 200,
		OrgID: 3, APIKeyID: 5, PriceMultiplier: 1.2,
		InputTokens: 10000, OutputTokens: 500, CacheReadTokens: 8000, CacheCreationTokens: 1000, CacheCreation1hTokens: 400,
		InputPrice: 2, OutputPrice: 10,
	}
	cache := AnthropicCachePricing
	cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost, &cc.Discount
	entry.PricingInputs = TokenPricingInputs(cache, 1)
	return entry
}

func TestUsageService_WritesBillingLinesWithTheRow(t *testing.T) {
	t.Parallel()
	db := linesSQLite(t, true)
	repo := repository.NewUsageLogRepo(db)
	svc := NewUsageService(repo)
	require.True(t, repo.BillingLinesEnabled())

	require.NoError(t, svc.LogChecked(t.Context(), tokenEntry("evt-1")))
	assert.EqualValues(t, 1, ledgerRows(t, db, "usage_logs"))
	assert.EqualValues(t, 5, ledgerRows(t, db, "usage_billing_lines"))

	var row model.UsageLog
	require.NoError(t, db.First(&row, "event_id = ?", "evt-1").Error)
	var lines []model.UsageBillingLine
	require.NoError(t, db.Where("event_id = ?", "evt-1").Order("line_no").Find(&lines).Error)
	require.Len(t, lines, 5)
	var supplier, customer float64
	for i, l := range lines {
		assert.Equal(t, int16(i+1), l.LineNo)
		assert.WithinDuration(t, row.CreatedAt, l.CreatedAt, 0, "a line is stamped with its row's time")
		supplier += l.SupplierAmount
		customer += l.CustomerAmount
	}
	assert.Equal(t, toUnits(row.Cost), toUnits(supplier), "the lines add up to the row's cost")
	assert.Equal(t, toUnits(row.BillableCost), toUnits(customer), "and to what the customer pays")
}

func TestUsageService_BatchWritesLinesAndReplayAddsNothing(t *testing.T) {
	t.Parallel()
	db := linesSQLite(t, true)
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	// One of the three consumed nothing: a rejected request has no lines.
	batch := []*UsageEntry{tokenEntry("evt-1"), {EventID: "evt-2", RouteType: "openai", StatusCode: 429, ErrorType: "rate_limit"}, tokenEntry("evt-3")}
	require.NoError(t, svc.LogBatchChecked(t.Context(), batch))
	assert.EqualValues(t, 3, ledgerRows(t, db, "usage_logs"))
	assert.EqualValues(t, 10, ledgerRows(t, db, "usage_billing_lines"))

	// A replay round holds the same events: nothing is written twice.
	require.NoError(t, svc.LogBatchChecked(t.Context(), batch))
	assert.EqualValues(t, 3, ledgerRows(t, db, "usage_logs"))
	assert.EqualValues(t, 10, ledgerRows(t, db, "usage_billing_lines"))
}

// A database without the lines table — a test's schema, or anything else
// that never ran migration 000152 — is written rows exactly as before: no
// lines are derived, none are tried, nothing is said. Every way in: one row
// at a time (LogChecked, Log) and a batch. Not parallel: it reads
// process-wide counters and the default logger.
func TestUsageService_WithoutTheLinesTableWritesRowsAsBefore(t *testing.T) {
	db := linesSQLite(t, false)
	repo := repository.NewUsageLogRepo(db)
	svc := NewUsageService(repo)

	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	failedBefore := testutil.ToFloat64(billingLinesWriteFailedTotal)
	writtenBefore := testutil.ToFloat64(billingLinesWrittenTotal)

	require.NoError(t, svc.LogChecked(t.Context(), tokenEntry("evt-1")))
	svc.Log(t.Context(), tokenEntry("evt-2"))
	require.NoError(t, svc.LogBatchChecked(t.Context(), []*UsageEntry{tokenEntry("evt-3"), tokenEntry("evt-4")}))
	// A row that consumed and was not charged: it would have lines.
	svc.Log(t.Context(), &UsageEntry{EventID: "evt-free", RouteType: "openai", StatusCode: 200, InputTokens: 600, OutputTokens: 600})

	assert.EqualValues(t, 5, ledgerRows(t, db, "usage_logs"))
	assert.False(t, repo.BillingLinesEnabled(), "a database without the table is not written lines")
	assert.Equal(t, failedBefore, testutil.ToFloat64(billingLinesWriteFailedTotal), "no lines were tried")
	assert.Equal(t, writtenBefore, testutil.ToFloat64(billingLinesWrittenTotal), "and none were written")
	assert.NotContains(t, logs.String(), "billing lines", "and nothing was said")
}

// A row without lines takes the path every row took before the lines
// existed, with the lines table present: its row is inserted once and the
// lines table is not touched. Counted per table — GORM wraps every single
// write in a transaction of its own, so "inside a transaction" does not
// tell the two paths apart; what they write does.
func TestUsageService_RowWithoutLinesTakesThePlainInsert(t *testing.T) {
	t.Parallel()
	db := linesSQLite(t, true)
	svc := NewUsageService(repository.NewUsageLogRepo(db))

	inserts := map[string]int{}
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:count", func(tx *gorm.DB) {
		inserts[tx.Statement.Table]++
	}))

	rejected := &UsageEntry{EventID: "evt-rejected", RouteType: "openai", StatusCode: 429, ErrorType: "rate_limit", ErrorStage: "limiter"}
	require.NoError(t, svc.LogChecked(t.Context(), rejected))
	assert.Equal(t, map[string]int{"usage_logs": 1}, inserts, "a rejected request: one insert, nothing else")

	inserts = map[string]int{}
	require.NoError(t, svc.LogChecked(t.Context(), tokenEntry("evt-priced")))
	assert.Equal(t, map[string]int{"usage_logs": 1, "usage_billing_lines": 5}, inserts, "a priced row: its row, then its lines")
}

// The lines table is there when first asked for and gone at the next write —
// the migration has not run on this database. The row is written, the
// recording of lines stops, and it is said once.
func TestUsageService_MissingLinesTableWritesTheRowAndStops(t *testing.T) {
	db := linesSQLite(t, true)
	repo := repository.NewUsageLogRepo(db)
	svc := NewUsageService(repo)
	require.True(t, repo.BillingLinesEnabled())
	require.NoError(t, db.Exec("DROP TABLE usage_billing_lines").Error)

	failedBefore := testutil.ToFloat64(billingLinesWriteFailedTotal)
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	require.NoError(t, svc.LogChecked(t.Context(), tokenEntry("evt-1")))
	assert.EqualValues(t, 1, ledgerRows(t, db, "usage_logs"), "the billing row is in")
	assert.False(t, repo.BillingLinesEnabled(), "no more lines are attempted")
	assert.Contains(t, logs.String(), "missing")
	assert.Equal(t, failedBefore+1, testutil.ToFloat64(billingLinesWriteFailedTotal), "counted once")
}

// The table is there and refuses the lines: every usage row of the write is
// still written, alone; lines keep being attempted, it may be this batch.
// Not parallel: it reads process-wide counters, the default logger and the
// failure log's clock.
func TestUsageService_RejectedLinesStillWriteTheUsageRows(t *testing.T) {
	db := linesSQLite(t, false)
	require.NoError(t, db.Exec(`CREATE TABLE usage_billing_lines (
		event_id TEXT PRIMARY KEY, line_no INTEGER, created_at datetime, org_id INTEGER, api_key_id INTEGER,
		model_used TEXT, currency TEXT, meter TEXT, unit TEXT,
		quantity REAL CHECK (quantity < 0),
		supplier_unit_price REAL, list_unit_price REAL, customer_unit_price REAL, supplier_amount REAL, customer_amount REAL, rules TEXT, attrs TEXT)`).Error)
	repo := repository.NewUsageLogRepo(db)
	svc := NewUsageService(repo)

	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	linesFailureLoggedAt.Store(0)
	failedBefore := testutil.ToFloat64(billingLinesWriteFailedTotal)
	writtenBefore := testutil.ToFloat64(billingLinesWrittenTotal)

	batch := []*UsageEntry{tokenEntry("evt-1"), tokenEntry("evt-2"), {EventID: "evt-3", RouteType: "openai", StatusCode: 400, ErrorType: "bad_request"}}
	require.NoError(t, svc.LogBatchChecked(t.Context(), batch))
	assert.EqualValues(t, 3, ledgerRows(t, db, "usage_logs"), "every usage row of the batch is in")
	assert.EqualValues(t, 0, ledgerRows(t, db, "usage_billing_lines"), "nothing went into the lines table")
	assert.True(t, repo.BillingLinesEnabled(), "the table is there: the next write tries again")

	// And it stays that way — the next round, and the one-row path — with
	// every row still stored and each write answering nil: that answer is
	// what lets a spool drop the row, so a persistent failure of the lines
	// holds nothing back.
	require.NoError(t, svc.LogBatchChecked(t.Context(), []*UsageEntry{tokenEntry("evt-4"), tokenEntry("evt-5")}))
	require.NoError(t, svc.LogChecked(t.Context(), tokenEntry("evt-6")))
	assert.EqualValues(t, 6, ledgerRows(t, db, "usage_logs"))
	assert.Equal(t, failedBefore+3, testutil.ToFloat64(billingLinesWriteFailedTotal), "each write that fell back is counted")
	assert.Equal(t, writtenBefore, testutil.ToFloat64(billingLinesWrittenTotal), "and nothing counts as written")

	// A failure that may be there at every write is said once in a while,
	// not once per batch: one line for three failed writes.
	assert.Equal(t, 1, strings.Count(logs.String(), "billing lines could not be written"), logs.String())
}

// When the usage row itself cannot be written, the write fails as it always
// did: the insert is tried once, its error is returned, and nothing is
// counted or retried as a lines failure.
func TestUsageService_UsageRowFailureIsNotRetried(t *testing.T) {
	t.Parallel()
	db := linesSQLite(t, true)
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	require.NoError(t, db.Exec("DROP TABLE usage_logs").Error)

	var inserts atomic.Int32
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:count", func(*gorm.DB) { inserts.Add(1) }))

	failing := tokenEntry("evt-1")
	failing.EventTime = time.Now() // a timed event goes straight to the insert
	require.Error(t, svc.LogChecked(t.Context(), failing))
	assert.Equal(t, int32(1), inserts.Load(), "the usage insert was tried exactly once")
}

// Against a real PostgreSQL server, on the schema the migrations build. The
// lines are stored in numeric(18,8) next to a cost in numeric(16,8): their
// sums have to equal the stored totals exactly, which they do only if a
// line is rounded the way the column rounds the float it is given. Not
// parallel: dialecttest.PG moves the working directory.
func TestUsageService_BillingLinesOnPostgreSQL(t *testing.T) {
	db := dialecttest.PG(t).DB
	require.True(t, db.Migrator().HasTable(&model.UsageBillingLine{}), "migration 000152 creates the table")
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	ctx := t.Context()

	// Enough events for the lines to outgrow one statement (500 a
	// statement): every kind of priced call, with numbers that do not divide
	// evenly at the ledger's precision.
	rng := rand.New(rand.NewSource(20261229))
	prices := []float64{2, 0.15, 0.000015, 3.333333333333, 0.071, 12.5, 1e-06}
	var batch []*UsageEntry
	for i := 0; i < 300; i++ {
		id := fmt.Sprintf("pg-evt-%03d", i)
		at := time.Now().UTC()
		switch i % 5 {
		case 0, 1:
			entry := &UsageEntry{
				EventID: id, EventTime: at, RouteType: "openai", ModelRequested: "m", ModelUsed: "m-used", StatusCode: 200,
				// No key or org id: the real schema checks both against their tables.
				PriceMultiplier: 1 + rng.Float64()*2,
				InputTokens:     rng.Intn(200000), OutputTokens: rng.Intn(50000), CacheReadTokens: rng.Intn(100000), CacheCreationTokens: rng.Intn(9000), CacheCreation1hTokens: rng.Intn(3000),
				InputPrice: prices[rng.Intn(len(prices))], OutputPrice: prices[rng.Intn(len(prices))],
			}
			cache := AnthropicCachePricing
			tier := []float64{1, 0.5, 2}[rng.Intn(3)]
			cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
			entry.PrecomputedCost, entry.CacheDiscount = cc.Cost*tier, costPtrOf(cc.Discount*tier)
			entry.PricingInputs = TokenPricingInputs(cache, tier)
			batch = append(batch, entry)
		case 2:
			images := 1 + i%7
			batch = append(batch, &UsageEntry{
				EventID: id, EventTime: at, RouteType: "images", ModelUsed: "img", StatusCode: 200, PriceMultiplier: 1.3,
				PrecomputedCost: 0.04 * float64(images),
				Meters:          []Meter{ImageMeter(images, 0.04, "1024x1024", "hd")},
			})
		case 3:
			seconds := rng.Float64() * 600
			batch = append(batch, &UsageEntry{
				EventID: id, EventTime: at, RouteType: "audio", ModelUsed: "stt", StatusCode: 200,
				PrecomputedCost: 0.00025 * seconds,
				Meters:          []Meter{TranscriptionSecondMeter(seconds, 0.00025)},
			})
		case 4:
			batch = append(batch, &UsageEntry{
				EventID: id, EventTime: at, RouteType: "video", ModelUsed: "vid", StatusCode: 200,
				PrecomputedCost: 0.5,
				Meters:          []Meter{VideoMeter(0.5, map[string]any{"priced_by": "video"})},
			})
		}
	}
	// One that consumed nothing: no lines, and nothing for the checks below
	// to find.
	batch = append(batch, &UsageEntry{EventID: "pg-evt-rejected", EventTime: time.Now().UTC(), RouteType: "openai", StatusCode: 429, ErrorType: "rate_limit"})

	// What the batch should produce, by the derivation itself.
	var wantLines int
	for _, e := range batch {
		lines, ok := BuildBillingLines(buildUsageLog(e), e)
		require.True(t, ok)
		require.False(t, unattributed(lines), "event %s", e.EventID)
		wantLines += len(lines)
	}
	require.Greater(t, wantLines, repository.BillingLinesChunk, "enough lines to outgrow one statement")

	require.NoError(t, svc.LogBatchChecked(ctx, batch))
	assert.EqualValues(t, len(batch), ledgerRows(t, db, "usage_logs"))
	assert.EqualValues(t, wantLines, ledgerRows(t, db, "usage_billing_lines"))

	// The rule, on the stored numbers: every priced row's lines add up to
	// its cost and to what the customer pays, to the unit.
	var mismatching int64
	require.NoError(t, db.Raw(`
		SELECT count(*) FROM usage_logs u
		WHERE u.cost > 0 AND NOT EXISTS (
			SELECT 1 FROM (
				SELECT event_id, sum(supplier_amount) AS s, sum(customer_amount) AS c
				FROM usage_billing_lines GROUP BY event_id
			) l WHERE l.event_id = u.event_id AND l.s = u.cost AND l.c = u.billable_cost)`).Scan(&mismatching).Error)
	assert.Zero(t, mismatching, "priced rows whose lines do not add up to the stored totals exactly")

	// The same batch again, as a replay round holds it: nothing twice.
	require.NoError(t, svc.LogBatchChecked(ctx, batch))
	assert.EqualValues(t, len(batch), ledgerRows(t, db, "usage_logs"))
	assert.EqualValues(t, wantLines, ledgerRows(t, db, "usage_billing_lines"))
}

// A tie at the ledger's precision — one token at 0.000015 a thousand is
// exactly 1.5 units — has to land on the same digit in the row and in the
// line. Not parallel.
func TestUsageService_TieRoundsTheSameInTheRowAndTheLine(t *testing.T) {
	db := dialecttest.PG(t).DB
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	for i, price := range []float64{0.000015, 0.000025, 0.000035, 0.000045} {
		entry := &UsageEntry{EventID: fmt.Sprintf("pg-tie-%d", i), EventTime: time.Now().UTC(), RouteType: "openai", ModelUsed: "m", StatusCode: 200, InputTokens: 1, InputPrice: price}
		require.NoError(t, svc.LogChecked(t.Context(), entry))
	}
	var rows []struct {
		EventID        string
		Cost           string
		SupplierAmount string
	}
	require.NoError(t, db.Raw(`SELECT u.event_id, u.cost::text, l.supplier_amount::text AS supplier_amount
		FROM usage_logs u JOIN usage_billing_lines l ON l.event_id = u.event_id ORDER BY u.event_id`).Scan(&rows).Error)
	require.Len(t, rows, 4)
	for _, r := range rows {
		assert.Equal(t, r.Cost, r.SupplierAmount, "%s: the stored cost and the stored line are the same number to the last digit", r.EventID)
	}
}

// A video is billed when it completes, outside any request. Priced by the
// piece, the line carries the mapping's price as list and effective price
// alike; when the upstream reports what it charged, that figure is the
// effective price and there is no list price — only what the upstream said
// about the video.
func TestUsageService_VideoLinesFollowTheSettlement(t *testing.T) {
	t.Parallel()

	t.Run("priced by the piece", func(t *testing.T) {
		t.Parallel()
		e := newVideoEnv(t)
		require.NoError(t, e.db.AutoMigrate(&model.UsageBillingLine{}))
		_, err := e.svc.SubmitTask(t.Context(), VideoSubmitParams{
			UpstreamTaskID: "up-1", ProviderName: "stub-video", APIKey: "vendor-key", Model: "vid",
			OrgID: 9, InputPrice: 1.5, PriceMultiplier: 2.0,
		})
		require.NoError(t, err)
		e.stub.setStatus("completed", false)
		e.svc.settlePending(t.Context())

		row := e.usageRows(t)
		require.Len(t, row, 1)
		var lines []*model.UsageBillingLine
		require.NoError(t, e.db.Where("event_id = ?", row[0].EventID).Find(&lines).Error)
		require.Len(t, lines, 1)
		l := lines[0]
		assert.Equal(t, model.BillingMeterVideo, l.Meter)
		assert.Equal(t, "video", l.Unit)
		assert.Equal(t, float64(1), l.Quantity)
		assert.Equal(t, 1.5, l.SupplierUnitPrice)
		require.NotNil(t, l.ListUnitPrice)
		assert.Equal(t, 1.5, *l.ListUnitPrice, "the mapping's price is the list price")
		assert.Equal(t, 3.0, l.CustomerUnitPrice)
		assert.Equal(t, 1.5, l.SupplierAmount)
		assert.Equal(t, 3.0, l.CustomerAmount)
		assert.Equal(t, "video", attrsOf(t, l)["priced_by"])
		assert.False(t, unattributed(lines))
	})

	// Where a pricing rule halved the mapping's price before the task was
	// submitted, the task is billed at the rule's price and its line still
	// names the mapping's.
	t.Run("priced by the piece under a pricing rule", func(t *testing.T) {
		t.Parallel()
		e := newVideoEnv(t)
		require.NoError(t, e.db.AutoMigrate(&model.UsageBillingLine{}))
		_, err := e.svc.SubmitTask(t.Context(), VideoSubmitParams{
			UpstreamTaskID: "up-1", ProviderName: "stub-video", APIKey: "vendor-key", Model: "vid",
			OrgID: 9, InputPrice: 0.75, ListInputPrice: 1.5,
		})
		require.NoError(t, err)
		e.stub.setStatus("completed", false)
		e.svc.settlePending(t.Context())

		row := e.usageRows(t)
		require.Len(t, row, 1)
		assert.Equal(t, 0.75, row[0].Cost, "billed at the rule's price")
		var lines []*model.UsageBillingLine
		require.NoError(t, e.db.Where("event_id = ?", row[0].EventID).Find(&lines).Error)
		require.Len(t, lines, 1)
		assert.Equal(t, 0.75, lines[0].SupplierUnitPrice)
		require.NotNil(t, lines[0].ListUnitPrice)
		assert.Equal(t, 1.5, *lines[0].ListUnitPrice, "the line names the mapping's price")
	})

	t.Run("the upstream reports its charge", func(t *testing.T) {
		t.Parallel()
		e := newVideoEnv(t)
		require.NoError(t, e.db.AutoMigrate(&model.UsageBillingLine{}))
		e.stub.usage = &domain.VideoUsage{Cost: 2.25, DurationSeconds: 6, Resolution: "1280x720"}
		_, err := e.svc.SubmitTask(t.Context(), VideoSubmitParams{
			UpstreamTaskID: "up-1", ProviderName: "stub-video", APIKey: "vendor-key", Model: "vid",
			OrgID: 9, InputPrice: 1.5, PriceMultiplier: 2.0,
		})
		require.NoError(t, err)
		e.stub.setStatus("completed", false)
		e.svc.settlePending(t.Context())

		row := e.usageRows(t)
		require.Len(t, row, 1)
		assert.Equal(t, 2.25, row[0].Cost)
		var lines []*model.UsageBillingLine
		require.NoError(t, e.db.Where("event_id = ?", row[0].EventID).Find(&lines).Error)
		require.Len(t, lines, 1)
		l := lines[0]
		assert.Equal(t, model.BillingMeterVideo, l.Meter)
		assert.Equal(t, 2.25, l.SupplierUnitPrice)
		assert.Nil(t, l.ListUnitPrice, "the upstream's figure has no list price of its own")
		assert.Equal(t, 4.5, l.CustomerUnitPrice)
		assert.Equal(t, 2.25, l.SupplierAmount)
		assert.Equal(t, 4.5, l.CustomerAmount)
		attrs := attrsOf(t, l)
		assert.Equal(t, "upstream", attrs["priced_by"])
		assert.Equal(t, float64(6), attrs["duration_seconds"])
		assert.Equal(t, "1280x720", attrs["resolution"])
	})
}
