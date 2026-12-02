package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Cross-replica calibration-lock regression suite (supervisor review): the
// lock must actually be a lock — manual/scheduled entry points share it,
// store failures SKIP (never run unlocked), and a lease that expires mid-run
// is rejected at write time by ownership check.

func newCalibrationFixture(t *testing.T) (*BudgetCalibrationService, *BudgetCalibrationService, *miniredis.Miniredis, *gorm.DB) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Team{}, &model.Organization{}, &model.APIKey{}, &model.UsageLog{}, &model.BudgetSnapshot{}))
	// One team with a budget forces at least one calibrated Redis write,
	// exercising the ownership-checked script on every round.
	require.NoError(t, db.Create(&model.Team{Name: "t1", BudgetLimit: 100, BudgetPeriod: "monthly"}).Error)
	a := NewBudgetCalibrationService(db, rdb)
	b := NewBudgetCalibrationService(db, rdb)
	return a, b, mr, db
}

// Two replicas racing (one manual trigger, one scheduled round): exactly one
// wins the lock; the other gets a RECOGNIZABLE held error — never a silent
// unlocked run.
func TestCalibrationLock_TwoReplicasManualVsScheduled(t *testing.T) {
	a, b, mr, _ := newCalibrationFixture(t)
	ctx := context.Background()

	// Deterministic contention: a grabs the lock first and holds it.
	token, release, err := a.acquireCalibrationLock(ctx)
	require.NoError(t, err)
	require.NotNil(t, release)
	require.NotEmpty(t, token)
	require.True(t, mr.Exists(calibrationLockKey))

	// The scheduled round on the other replica must skip.
	bErr := b.CalibrateOnce(ctx)
	require.True(t, errors.Is(bErr, ErrCalibrationLockHeld), "want ErrCalibrationLockHeld, got %v", bErr)

	release()
	// After release the other replica's MANUAL trigger succeeds end to end.
	require.NoError(t, b.CalibrateOnce(ctx))
}

// Two concurrent manual triggers from two replicas: exactly one success.
func TestCalibrationLock_TwoReplicasConcurrentManual(t *testing.T) {
	a, b, _, _ := newCalibrationFixture(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, svc := range []*BudgetCalibrationService{a, b} {
		wg.Add(1)
		go func(i int, svc *BudgetCalibrationService) {
			defer wg.Done()
			errs[i] = svc.CalibrateOnce(ctx)
		}(i, svc)
	}
	wg.Wait()
	held := 0
	for _, e := range errs {
		if errors.Is(e, ErrCalibrationLockHeld) {
			held++
		} else {
			require.NoError(t, e)
		}
	}
	require.Equal(t, 1, held, "exactly one replica must lose the lock race (errs=%v)", errs)
}

// Redis (lock store) failure: the round must SKIP with a recognizable
// error — the old behavior of proceeding unlocked is gone.
func TestCalibrationLock_StoreFailureSkipsNeverUnlocked(t *testing.T) {
	a, _, mr, _ := newCalibrationFixture(t)
	ctx := context.Background()
	mr.Close() // store down

	err := a.CalibrateOnce(ctx)
	require.True(t, errors.Is(err, ErrCalibrationLockUnavailable), "want ErrCalibrationLockUnavailable, got %v", err)
	// The scheduled path handles the same error without panicking.
	a.calibrateAll(ctx)
}

// Lease expiry: after TTL the lock is free for a new holder, and the STALE
// holder's writes are rejected by the ownership check inside the calibrated
// write (write-time ownership, not just acquisition-time).
func TestCalibrationLock_LeaseExpiryAndStaleHolderWriteRejected(t *testing.T) {
	a, b, mr, db := newCalibrationFixture(t)
	ctx := context.Background()

	staleToken, release, err := a.acquireCalibrationLock(ctx)
	require.NoError(t, err)
	require.NotNil(t, release)

	// Expire the lease out from under the stale holder.
	mr.FastForward(calibrationLockTTL + time.Minute)
	require.False(t, mr.Exists(calibrationLockKey), "lease should have expired")

	// A new holder may now acquire…
	newToken, newRelease, err := b.acquireCalibrationLock(ctx)
	require.NoError(t, err)
	require.NotNil(t, newRelease)
	require.NotEqual(t, staleToken, newToken)

	// …and the stale holder's calibrated page apply is REJECTED (res==-1
	// path) — atomic raise+certify means the rejection leaves BOTH the
	// counter and the row's settledmark untouched.
	tm := int64(1)
	require.NoError(t, db.Create(&model.UsageLog{RequestID: "stale-1", TeamID: &tm, Cost: 42.0, Currency: "CNY",
		RouteType: "openai", StatusCode: 200, CreatedAt: time.Now().UTC().Add(-time.Minute)}).Error)
	start, end := periodBoundaries("monthly")
	_, lerr := a.calibrateTarget(ctx, staleToken, "team", 1, PeriodKey("monthly"), "monthly", start, end)
	require.True(t, errors.Is(lerr, ErrCalibrationLockLost), "stale holder write must be rejected, got %v", lerr)

	// The budget counter AND the mark must be untouched by the rejected apply.
	val, err := a.rdb.Get(ctx, "budget:team:1:"+PeriodKey("monthly")).Result()
	require.True(t, errors.Is(err, redis.Nil), "rejected write must not create the counter, got %q", val)
	require.False(t, mr.Exists(settledMarkKey("team", "1", "stale-1")), "rejected apply must not certify the row")

	// The new holder's page goes through — raise AND mark in one invocation.
	spent, cerr := b.calibrateTarget(ctx, newToken, "team", 1, PeriodKey("monthly"), "monthly", start, end)
	require.NoError(t, cerr)
	require.Equal(t, 42.0, spent)
	got, err := a.rdb.Get(ctx, "budget:team:1:"+PeriodKey("monthly")).Float64()
	require.NoError(t, err)
	require.Equal(t, 42.0, got)
	require.True(t, mr.Exists(settledMarkKey("team", "1", "stale-1")), "accepted apply must certify the row atomically")

	newRelease()
	release() // stale token: unlock script is a no-op (ownership mismatch)
}

func TestBudgetCalibration_UsesBillableCostWithLegacyFallback(t *testing.T) {
	a, _, _, db := newCalibrationFixture(t)
	ctx := context.Background()

	token, release, err := a.acquireCalibrationLock(ctx)
	require.NoError(t, err)
	defer release()

	tm := int64(2)
	now := time.Now().UTC().Add(-time.Minute)
	rows := []model.UsageLog{
		// Markup row (1.5×): billable_cost=15 wins over cost=10.
		{RequestID: "bc-markup", TeamID: &tm, Cost: 10.0, BillableCost: 15.0, Currency: "CNY", RouteType: "openai", StatusCode: 200, CreatedAt: now},
		// Discount row (0.5×): billable_cost=5 wins over cost=10.
		{RequestID: "bc-discount", TeamID: &tm, Cost: 10.0, BillableCost: 5.0, Currency: "CNY", RouteType: "openai", StatusCode: 200, CreatedAt: now},
		// Pre-000070 legacy row (billable_cost=0): falls back to cost=10.
		{RequestID: "bc-legacy", TeamID: &tm, Cost: 10.0, BillableCost: 0, Currency: "CNY", RouteType: "openai", StatusCode: 200, CreatedAt: now},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}

	start, end := periodBoundaries("monthly")
	spent, cerr := a.calibrateTarget(ctx, token, "team", tm, PeriodKey("monthly"), "monthly", start, end)
	require.NoError(t, cerr)
	require.InDelta(t, 30.0, spent, 1e-9, "15 (markup) + 5 (discount) + 10 (legacy fallback)")
}

// Regression: BudgetSnapshot rows created by calibration must populate OrgID so
// org-scoped admins can read BudgetHistory (which filters WHERE org_id = ?).
func TestBudgetCalibration_SnapshotsCarryOrgID(t *testing.T) {
	t.Parallel()
	a, _, _, db := newCalibrationFixture(t)
	ctx := context.Background()

	orgID := int64(42)
	teamID := int64(77)
	keyID := int64(88)
	require.NoError(t, db.Create(&model.Organization{ID: orgID, Name: "acme", Status: 1, BudgetLimit: 500, BudgetPeriod: "monthly"}).Error)
	require.NoError(t, db.Create(&model.Team{ID: teamID, OrgID: &orgID, Name: "eng", BudgetLimit: 200, BudgetPeriod: "monthly"}).Error)
	require.NoError(t, db.Create(&model.APIKey{ID: keyID, OrgID: &orgID, TeamID: &teamID, Name: "k1", KeyPrefix: "cl-1", KeyHash: "h1", Status: 1, MaxBudget: 100, BudgetPeriod: "monthly", PriceMultiplier: 2.0}).Error)

	now := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, db.Create(&model.UsageLog{
		RequestID: "org-snap-1", APIKeyID: &keyID, TeamID: &teamID, OrgID: &orgID,
		Cost: 5.0, BillableCost: 10.0, Currency: "CNY", RouteType: "openai", StatusCode: 200, CreatedAt: now,
	}).Error)

	require.NoError(t, a.CalibrateOnce(ctx))

	pk := PeriodKey("monthly")
	for _, tc := range []struct {
		targetType string
		targetID   int64
	}{
		{"org", orgID},
		{"team", teamID},
		{"key", keyID},
	} {
		var snap model.BudgetSnapshot
		require.NoError(t, db.Where("target_type = ? AND target_id = ? AND period_key = ?", tc.targetType, tc.targetID, pk).First(&snap).Error,
			"missing snapshot for %s:%d", tc.targetType, tc.targetID)
		require.NotNil(t, snap.OrgID, "%s:%d snapshot must carry OrgID", tc.targetType, tc.targetID)
		require.Equal(t, orgID, *snap.OrgID, "%s:%d snapshot OrgID mismatch", tc.targetType, tc.targetID)
		require.InDelta(t, 10.0, snap.Spent, 1e-9, "%s:%d snapshot spent should reflect billable_cost", tc.targetType, tc.targetID)
	}
}
