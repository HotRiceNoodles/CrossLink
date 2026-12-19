package service

// Regression (2026-12-17, enterprise live verification): the enforcement
// counter can be raised OUTSIDE this service. The commercial overlay's
// single-target calibration and its budget-request approval move
// budget:{scope}:{id}:{pk} up to the ledger SUM and write nothing else
// (budgetRaiseOnlyScript, overlay/admin/budget.go). The next full round then
// saw no watermark / no budgetset — or a v3 watermark with the rows unproven
// — ran the NORMAL path, and its near pass re-claimed the last ~25h of rows
// through the settle script ON TOP of the raise: budget 580 against a 540
// ledger, INVARIANT DRIFT logged, never healed (raise-only). The legacy
// budget-only writers (ReportUsage / AdjustBudget — playground, video tasks)
// leave the same footprint.
//
// Every F1' script moves the counter together with its parts (budget ==
// settled + resv + shadow after each atomic step), so a counter AHEAD of its
// parts by more than the invariant's noise is exactly that footprint. Such a
// round takes the absolute (B3) path instead:
//   AR1 fresh namespace raised before the first round — no re-claim;
//   AR2 steady v3 watermark, the raise absorbed unproven rows — counted once;
//   AR3 legacy ReportUsage increment — counted once;
//   AR4 a consistent counter (live reservation, no-op raise, sub-noise skew)
//      keeps the normal path — no false positive;
//   AR5 after the absolute round a live request settles exactly once;
//   AR6 a raise that ignored a live reservation converges to the r-aware
//      target.
//
// Each scenario takes the service, the Redis client and the DB the caller
// wired, so the same body runs on miniredis + sqlite (below) and — gated on
// CL_TEST_PG_DSN — on a real PostgreSQL (the production ABS path).

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/crosslink/internal/model"
)

// overlayRaiseOnlyScript is the commercial overlay's script, verbatim
// (overlay/admin/budget.go): the counter moves up to the ledger total, never
// down; no settled, no proofs, no watermark.
const overlayRaiseOnlyScript = `
if redis.call("EXISTS", KEYS[1]) == 1 then
	local cur = tonumber(redis.call("GET", KEYS[1]) or "0")
	local db  = tonumber(ARGV[1])
	if db > cur then
		redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2])
	end
else
	redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2])
end
return 1
`

func seedRowsAgo(t *testing.T, db *gorm.DB, teamID int64, prefix string, n int, cost float64, age time.Duration) {
	t.Helper()
	tid := teamID
	rows := make([]model.UsageLog, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, model.UsageLog{
			RequestID: fmt.Sprintf("%s-%03d", prefix, i), TeamID: &tid, Cost: cost, Currency: "CNY",
			RouteType: "openai", StatusCode: 200, CreatedAt: time.Now().UTC().Add(-age),
		})
	}
	if err := db.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatalf("seed %s: %v", prefix, err)
	}
}

func raiseOutside(t *testing.T, rdb *redis.Client, scope, tid, pk string, ledgerSum float64) {
	t.Helper()
	key := fmt.Sprintf("budget:%s:%s:%s", scope, tid, pk)
	if err := rdb.Eval(context.Background(), overlayRaiseOnlyScript, []string{key},
		ledgerSum, PeriodTTL("monthly").Milliseconds()).Err(); err != nil {
		t.Fatalf("raise-only: %v", err)
	}
}

type counterSnap struct{ b, st, rv, sh float64 }

func readCounter(t *testing.T, rdb *redis.Client, scope, tid, pk string) counterSnap {
	t.Helper()
	ctx := context.Background()
	get := func(key string) float64 {
		v, err := rdb.Get(ctx, key).Float64()
		if err != nil && err != redis.Nil {
			t.Fatalf("get %s: %v", key, err)
		}
		return v
	}
	return counterSnap{
		get(fmt.Sprintf("budget:%s:%s:%s", scope, tid, pk)), get(budgetSettledKey(scope, tid, pk)),
		get(budgetResvKey(scope, tid, pk)), get(budgetShadowKey(scope, tid, pk)),
	}
}

func (c counterSnap) String() string {
	return fmt.Sprintf("budget=%.6f settled=%.6f resv=%.6f shadow=%.6f", c.b, c.st, c.rv, c.sh)
}

func requireCounter(t *testing.T, label string, c counterSnap, wantBudget, wantSettled float64) {
	t.Helper()
	if math.Abs(c.b-wantBudget) > 1e-9 || math.Abs(c.st-wantSettled) > 1e-9 {
		t.Fatalf("%s: %s, want budget %v / settled %v", label, c, wantBudget, wantSettled)
	}
}

func requireInvariant(t *testing.T, label string, c counterSnap) {
	t.Helper()
	if d := c.b - c.st - c.rv - c.sh; math.Abs(d) > invariantNoise {
		t.Fatalf("%s: invariant budget != settled+resv+shadow, drift %v (%s)", label, d, c)
	}
}

// watermarkGuard returns the guardID field of the v3 watermark. The normal
// path stores the FAR boundary (max id older than the guard horizon); the
// absolute path stores the period's max id — with near-only rows those are 0
// and MAX(id), which tells the two rounds apart.
func watermarkGuard(t *testing.T, rdb *redis.Client, scope string, id int64, pk string) string {
	t.Helper()
	wm, err := rdb.Get(context.Background(), fmt.Sprintf("budgetaudit:%s:%d:%s", scope, id, pk)).Result()
	if err != nil {
		t.Fatalf("watermark: %v", err)
	}
	parts := strings.Split(wm, "|")
	if len(parts) != 4 || parts[0] != "v3" {
		t.Fatalf("watermark %q is not v3", wm)
	}
	return parts[3]
}

func maxRowID(t *testing.T, db *gorm.DB, teamID int64) string {
	t.Helper()
	var mr struct{ MaxID int64 }
	if err := db.Model(&model.UsageLog{}).Select("COALESCE(MAX(id), 0) as max_id").
		Where("team_id = ?", teamID).Scan(&mr).Error; err != nil {
		t.Fatalf("max id: %v", err)
	}
	return fmt.Sprintf("%d", mr.MaxID)
}

func requireCertified(t *testing.T, rdb *redis.Client, tid string, prefix string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		req := fmt.Sprintf("%s-%03d", prefix, i)
		if rdb.Exists(context.Background(), fmt.Sprintf("calibcert:team:%s:%s", tid, req)).Val() != 1 {
			t.Fatalf("row %s not certified (a later near pass would re-claim it)", req)
		}
	}
}

// arRound runs one full round for the team, failing the test on error.
func arRound(t *testing.T, cal *BudgetCalibrationService, token string, tid int64) float64 {
	t.Helper()
	start, end := periodBoundaries("monthly")
	spent, err := cal.calibrateTarget(context.Background(), token, "team", tid, PeriodKey("monthly"), "monthly", start, end)
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	return spent
}

// AR1 — the overlay's single-target calibration runs before the first full
// round: counter == ledger, no settled, no proofs, no watermark.
func ar1Scenario(t *testing.T, cal *BudgetCalibrationService, rdb *redis.Client, db *gorm.DB, token string) {
	tid := int64(71)
	ts := fmt.Sprintf("%d", tid)
	seedRowsAgo(t, db, tid, "ar1", 12, 1.0, time.Minute) // all inside the near window
	pk := PeriodKey("monthly")
	raiseOutside(t, rdb, "team", ts, pk, 12.0)

	if spent := arRound(t, cal, token, tid); spent != 12.0 {
		t.Fatalf("AR1 spent=%v want 12.0", spent)
	}
	// Before the fix: 24/12 — the near pass re-claimed all 12 rows on top of
	// the raise (the 580/540 shape seen live).
	c := readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR1 after the round", c, 12.0, 12.0)
	requireInvariant(t, "AR1 after the round", c)
	if g, want := watermarkGuard(t, rdb, "team", tid, pk), maxRowID(t, db, tid); g != want {
		t.Fatalf("AR1 watermark guard=%s want the period max id %s (absolute round)", g, want)
	}
	requireCertified(t, rdb, ts, "ar1", 12)

	// The next round finds nothing to re-claim.
	arRound(t, cal, token, tid)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR1 second round", c, 12.0, 12.0)
	requireInvariant(t, "AR1 second round", c)
}

// AR2 — steady v3 watermark; rows reach the ledger without a settle (lost
// settle, direct insert) and a raise absorbs them into the counter only.
func ar2Scenario(t *testing.T, cal *BudgetCalibrationService, rdb *redis.Client, db *gorm.DB, token string) {
	tid := int64(72)
	ts := fmt.Sprintf("%d", tid)
	pk := PeriodKey("monthly")

	seedRowsAgo(t, db, tid, "ar2a", 6, 1.0, time.Minute)
	arRound(t, cal, token, tid)
	c := readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR2 round 1", c, 6.0, 6.0)
	if g := watermarkGuard(t, rdb, "team", tid, pk); g != "0" {
		t.Fatalf("AR2 round 1 watermark guard=%s want 0 (normal round: no far rows)", g)
	}

	seedRowsAgo(t, db, tid, "ar2b", 2, 1.0, time.Minute)
	raiseOutside(t, rdb, "team", ts, pk, 8.0)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR2 after the raise", c, 8.0, 6.0)

	arRound(t, cal, token, tid)
	// Before the fix: 10/8 — the two unproven rows re-claimed on top of the
	// raise.
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR2 round 2", c, 8.0, 8.0)
	requireInvariant(t, "AR2 round 2", c)
	if g, want := watermarkGuard(t, rdb, "team", tid, pk), maxRowID(t, db, tid); g != want {
		t.Fatalf("AR2 round 2 watermark guard=%s want the period max id %s (absolute round)", g, want)
	}
	requireCertified(t, rdb, ts, "ar2b", 2)
}

// AR3 — the legacy budget-only writer (playground / admin routes, video
// tasks): ReportUsage moves the counter and nothing else.
func ar3Scenario(t *testing.T, cal *BudgetCalibrationService, rdb *redis.Client, db *gorm.DB, token string) {
	tid := int64(73)
	ts := fmt.Sprintf("%d", tid)
	pk := PeriodKey("monthly")
	ctx := context.Background()

	seedRowsAgo(t, db, tid, "ar3a", 6, 1.0, time.Minute)
	arRound(t, cal, token, tid)
	c := readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR3 round 1", c, 6.0, 6.0)

	seedRowsAgo(t, db, tid, "ar3b", 1, 2.0, time.Minute)
	NewBudgetServiceWithMarkerTTL(rdb, time.Hour).ReportUsage(ctx, "team", ts, "monthly", 2.0)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR3 after ReportUsage", c, 8.0, 6.0)

	arRound(t, cal, token, tid)
	// Before the fix: 10/8 — the playground row counted twice.
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR3 round 2", c, 8.0, 8.0)
	requireInvariant(t, "AR3 round 2", c)
	requireCertified(t, rdb, ts, "ar3b", 1)
}

// AR4 — no false positives: a live reservation (counter == settled + resv),
// a raise that does not move the counter, and a skew below the invariant's
// noise all keep the round on the normal path.
func ar4Scenario(t *testing.T, cal *BudgetCalibrationService, rdb *redis.Client, db *gorm.DB, token string) {
	tid := int64(74)
	ts := fmt.Sprintf("%d", tid)
	pk := PeriodKey("monthly")
	ctx := context.Background()
	bs := NewBudgetServiceWithMarkerTTL(rdb, time.Hour)

	seedRowsAgo(t, db, tid, "ar4", 1, 1.0, time.Minute)
	_, _, written, exceeded := bs.ReserveScopeMarked(ctx, "team", ts, "monthly", pk, "ar4-live", 2.0, 1000)
	if !written || exceeded {
		t.Fatalf("AR4 reserve: written=%v exceeded=%v", written, exceeded)
	}
	arRound(t, cal, token, tid)
	// The near pass settles the row through its own script; the live hold stays.
	c := readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR4 round 1", c, 3.0, 1.0)
	if c.rv != 2.0 {
		t.Fatalf("AR4 round 1: live reservation must survive the round, resv=%v (%s)", c.rv, c)
	}
	if g := watermarkGuard(t, rdb, "team", tid, pk); g != "0" {
		t.Fatalf("AR4 round 1 watermark guard=%s want 0 (normal round)", g)
	}

	// A raise below the counter is a no-op; a skew under the noise threshold
	// is not an external raise.
	raiseOutside(t, rdb, "team", ts, pk, 1.0)
	rdb.IncrByFloat(ctx, "budget:team:"+ts+":"+pk, 0.005)
	arRound(t, cal, token, tid)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR4 round 2", c, 3.005, 1.0)
	if g := watermarkGuard(t, rdb, "team", tid, pk); g != "0" {
		t.Fatalf("AR4 round 2 watermark guard=%s want 0 (normal round)", g)
	}

	bs.SettleScope(ctx, "team", ts, "monthly", pk, "ar4-live", 3.0)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR4 after the settle", c, 4.005, 4.0)
	if c.rv != 0 {
		t.Fatalf("AR4 after the settle: resv must be released, resv=%v (%s)", c.rv, c)
	}
	arRound(t, cal, token, tid)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR4 round 3", c, 4.005, 4.0)
}

// AR5 — after an absolute round, live traffic settles exactly once.
func ar5Scenario(t *testing.T, cal *BudgetCalibrationService, rdb *redis.Client, db *gorm.DB, token string) {
	tid := int64(75)
	ts := fmt.Sprintf("%d", tid)
	pk := PeriodKey("monthly")
	ctx := context.Background()
	seedRowsAgo(t, db, tid, "ar5a", 6, 1.0, time.Minute)
	raiseOutside(t, rdb, "team", ts, pk, 6.0)
	arRound(t, cal, token, tid)
	c := readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR5 round 1", c, 6.0, 6.0)

	// A request in flight across the next round: reserved, its ledger row
	// landed, not yet settled by its owner.
	bs := NewBudgetServiceWithMarkerTTL(rdb, time.Hour)
	if _, _, w, x := bs.ReserveScopeMarked(ctx, "team", ts, "monthly", pk, "ar5-live", 2.0, 1000); !w || x {
		t.Fatal("AR5 reserve")
	}
	seedRowsAgo(t, db, tid, "ar5b", 1, 3.0, time.Minute)
	if err := db.Exec("UPDATE usage_logs SET request_id = ? WHERE request_id = ?", "ar5-live", "ar5b-000").Error; err != nil {
		t.Fatalf("AR5 rename: %v", err)
	}
	arRound(t, cal, token, tid)
	// The near pass settles the row against the live hold (cost - estimate);
	// the owner's own settle is then the duplicate no-op.
	bs.SettleScope(ctx, "team", ts, "monthly", pk, "ar5-live", 3.0)
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR5 after the owner's settle", c, 9.0, 9.0)
	requireInvariant(t, "AR5 after the owner's settle", c)
}

// AR6 — the overlay's raise targets the bare ledger SUM; with a live
// reservation the absolute round converges to the r-aware target.
func ar6Scenario(t *testing.T, cal *BudgetCalibrationService, rdb *redis.Client, db *gorm.DB, token string) {
	tid := int64(76)
	ts := fmt.Sprintf("%d", tid)
	pk := PeriodKey("monthly")
	ctx := context.Background()

	seedRowsAgo(t, db, tid, "ar6a", 6, 1.0, time.Minute)
	arRound(t, cal, token, tid)
	bs := NewBudgetServiceWithMarkerTTL(rdb, time.Hour)
	if _, _, w, x := bs.ReserveScopeMarked(ctx, "team", ts, "monthly", pk, "ar6-live", 2.0, 1000); !w || x {
		t.Fatal("AR6 reserve")
	}
	seedRowsAgo(t, db, tid, "ar6b", 3, 1.0, time.Minute)
	raiseOutside(t, rdb, "team", ts, pk, 9.0) // budget 8 -> 9; resv 2 ignored by the raise
	c := readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR6 after the raise", c, 9.0, 6.0)

	arRound(t, cal, token, tid)
	// Before the fix: 12/9 with resv 2 — drift 1.
	c = readCounter(t, rdb, "team", ts, pk)
	requireCounter(t, "AR6 round 2", c, 11.0, 9.0)
	requireInvariant(t, "AR6 round 2", c)
}

// raisedCounterScenarios lets a real-backend runner replay the same bodies.
var raisedCounterScenarios = []struct {
	name string
	run  func(*testing.T, *BudgetCalibrationService, *redis.Client, *gorm.DB, string)
}{
	{"AR1", ar1Scenario},
	{"AR2", ar2Scenario},
	{"AR3", ar3Scenario},
	{"AR4", ar4Scenario},
	{"AR5", ar5Scenario},
	{"AR6", ar6Scenario},
}

func runRaisedCounterScenarios(t *testing.T, newBackend func(t *testing.T) (*BudgetCalibrationService, *redis.Client, *gorm.DB)) {
	t.Helper()
	for _, sc := range raisedCounterScenarios {
		t.Run(sc.name, func(t *testing.T) {
			cal, rdb, db := newBackend(t)
			ctx := context.Background()
			token, rel, _ := cal.acquireCalibrationLock(ctx)
			if rel == nil {
				t.Fatalf("%s lock", sc.name)
			}
			defer rel()
			sc.run(t, cal, rdb, db, token)
		})
	}
}

func TestCalibrateTarget_RaisedOutsideCounter(t *testing.T) {
	runRaisedCounterScenarios(t, func(t *testing.T) (*BudgetCalibrationService, *redis.Client, *gorm.DB) {
		cal, _, rdb, db := newCalTargetHarness(t)
		return cal, rdb, db
	})
}

// The same scenarios on the production ABS path — PostgreSQL's REPEATABLE
// READ + pg_export_snapshot, which the paired-query sqlite branch above does
// not take. Gated on CL_TEST_PG_DSN like the X9/X10 rounds (Redis stays
// miniredis there too). Run:
//
//	CL_TEST_PG_DSN="host=... user=... password=... dbname=... sslmode=disable" \
//	  go test ./internal/service -run RaisedOutsideCounter_Postgres -count=1 -v
func TestCalibrateTarget_RaisedOutsideCounter_Postgres(t *testing.T) {
	dsn := os.Getenv("CL_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("requires a real PostgreSQL (CL_TEST_PG_DSN); sqlite takes the paired-query ABS path")
	}
	runRaisedCounterScenarios(t, func(t *testing.T) (*BudgetCalibrationService, *redis.Client, *gorm.DB) {
		// Fresh schema per scenario (same DB, dropped tables), like X9.
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatalf("open pg: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sqlDB.Close() })
		if err := db.Exec("DROP TABLE IF EXISTS usage_logs, budget_snapshots").Error; err != nil {
			t.Fatalf("drop: %v", err)
		}
		if err := db.AutoMigrate(&model.UsageLog{}, &model.BudgetSnapshot{}); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		return NewBudgetCalibrationService(db, rdb), rdb, db
	})
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureLogs redirects the default logger for the test and returns what it
// collected.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// The same footprint through the public entry: one team with a budget, the
// overlay's single-target calibration before the first full round, then the
// hourly round twice.
func TestCalibrateOnce_RaisedBeforeFirstRound(t *testing.T) {
	cal, _, mr, db := newCalibrationFixture(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := context.Background()
	var tm struct{ ID int64 }
	if err := db.Table("teams").Select("id").First(&tm).Error; err != nil {
		t.Fatalf("team: %v", err)
	}
	tid := fmt.Sprintf("%d", tm.ID)
	pk := PeriodKey("monthly")
	seedRowsAgo(t, db, tm.ID, "once", 12, 1.0, time.Minute)
	raiseOutside(t, rdb, "team", tid, pk, 12.0)

	logs := captureLogs(t)
	if err := cal.CalibrateOnce(ctx); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	// Before the fix: 24/12.
	c := readCounter(t, rdb, "team", tid, pk)
	requireCounter(t, "CalibrateOnce round 1", c, 12.0, 12.0)
	requireInvariant(t, "CalibrateOnce round 1", c)
	if strings.Contains(logs.String(), "INVARIANT DRIFT") {
		t.Fatalf("round 1 reported drift:\n%s", logs.String())
	}
	requireCertified(t, rdb, tid, "once", 12)

	if err := cal.CalibrateOnce(ctx); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	c = readCounter(t, rdb, "team", tid, pk)
	requireCounter(t, "CalibrateOnce round 2", c, 12.0, 12.0)
	requireInvariant(t, "CalibrateOnce round 2", c)
	// What the budget read (/teams/:id/budget) shows equals the ledger.
	if spent := NewBudgetService(rdb).GetCurrentSpent(ctx, "team", tid, "monthly"); math.Abs(spent-12.0) > 1e-9 {
		t.Fatalf("enforcement read=%v want 12.0", spent)
	}
}
