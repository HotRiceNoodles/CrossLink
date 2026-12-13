package service

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTokenQuotaService(t *testing.T) (*BudgetService, *miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewBudgetService(rdb), mr, rdb
}

func TestTokenQuota_ReserveAndSettle(t *testing.T) {
	t.Parallel()
	s, _, rdb := newTokenQuotaService(t)
	ctx := context.Background()
	const project = int64(7)

	// First admission of the period: no counter, no ledger source → seeded 0.
	usage, exceeded, pk, err := s.ReserveTokens(ctx, project, "monthly", 1000, 200, "r1")
	if err != nil || exceeded || usage != 200 || pk != PeriodKey("monthly") {
		t.Fatalf("reserve r1 = (%d, %v, %q, %v), want (200, false, the period key, nil)", usage, exceeded, pk, err)
	}
	if usage, exceeded, _, _ = s.ReserveTokens(ctx, project, "monthly", 1000, 300, "r2"); exceeded || usage != 500 {
		t.Fatalf("reserve r2 = (%d, %v), want (500, false): both reservations count", usage, exceeded)
	}

	// A third request does not fit: 500 held + 600 > 1000. Nothing is written.
	if usage, exceeded, _, _ := s.ReserveTokens(ctx, project, "monthly", 1000, 600, "r3"); !exceeded || usage != 500 {
		t.Fatalf("reserve r3 = (%d, %v), want refused at 500", usage, exceeded)
	}

	// Settling releases the reservation and records the actual tokens.
	s.SettleTokens(ctx, project, "monthly", pk, 200, 150, "r1")
	if got, _ := rdb.Get(ctx, tokenQuotaKey(project, pk)).Int64(); got != 150 {
		t.Fatalf("counter = %d after settle, want 150", got)
	}
	// Replaying the settle is a no-op.
	s.SettleTokens(ctx, project, "monthly", pk, 200, 150, "r1")
	if got, _ := rdb.Get(ctx, tokenQuotaKey(project, pk)).Int64(); got != 150 {
		t.Fatalf("counter = %d after a replayed settle, want 150 (exactly once)", got)
	}
	// The freed headroom is usable again: 150 + 300 (r2) + 550 fits.
	if usage, exceeded, _, _ := s.ReserveTokens(ctx, project, "monthly", 1000, 550, "r4"); exceeded || usage != 1000 {
		t.Fatalf("reserve r4 = (%d, %v), want admitted at exactly 1000", usage, exceeded)
	}
}

func TestTokenQuota_ExpiredReservationIsForgotten(t *testing.T) {
	t.Parallel()
	s, _, rdb := newTokenQuotaService(t)
	ctx := context.Background()
	const project = int64(8)
	pk := PeriodKey("monthly")

	if _, exceeded, _, err := s.ReserveTokens(ctx, project, "monthly", 1000, 400, "r-dead"); err != nil || exceeded {
		t.Fatalf("reserve: exceeded=%v err=%v", exceeded, err)
	}
	// The request died without settling; age its reservation past expiry.
	rdb.ZAdd(ctx, tokenQuotaResvKey(project, pk), redis.Z{Score: float64(time.Now().Add(-time.Hour).UnixMilli()), Member: tokenQuotaMember("r-dead", 400)})

	// Its tokens no longer hold headroom, and the next admission sweeps it.
	if usage, exceeded, _, _ := s.ReserveTokens(ctx, project, "monthly", 1000, 900, "r-live"); exceeded || usage != 900 {
		t.Fatalf("usage = %d exceeded = %v, want 900 admitted: the dead reservation is gone", usage, exceeded)
	}
	if n := rdb.ZCard(ctx, tokenQuotaResvKey(project, pk)).Val(); n != 1 {
		t.Fatalf("%d members left, want only the live one", n)
	}
}

func TestTokenQuota_LostCounterIsRebuiltFromTheLedger(t *testing.T) {
	t.Parallel()
	s, mr, _ := newTokenQuotaService(t)
	ctx := context.Background()
	const project = int64(9)
	pk := PeriodKey("monthly")
	var asked int64
	s.SetTokenUsageSource(func(ctx context.Context, projectID int64, since time.Time) (int64, error) {
		asked = projectID
		return 700, nil
	})

	// No counter (first request of the period, or Redis lost it): rebuilt.
	if usage, exceeded, _, err := s.ReserveTokens(ctx, project, "monthly", 1000, 200, "r1"); err != nil || exceeded || usage != 900 || asked != project {
		t.Fatalf("reserve after a loss = (%d, %v, err %v, asked %d), want (900, false, nil, %d)", usage, exceeded, err, asked, project)
	}
	// The ledger is consulted once: the counter now exists.
	asked = 0
	if usage, _, _, _ := s.ReserveTokens(ctx, project, "monthly", 1000, 50, "r2"); usage != 950 || asked != 0 {
		t.Fatalf("second reserve: usage = %d asked = %d, want 950 and no ledger read", usage, asked)
	}
	mr.Del(tokenQuotaKey(project, pk))
	if usage, _, _, _ := s.ReserveTokens(ctx, project, "monthly", 1000, 200, "r3"); usage != 950 {
		t.Fatalf("after the counter disappears again: usage = %d, want it rebuilt to 700 + 250 held", usage)
	}
	if got := s.CurrentTokenUsage(ctx, project, "monthly"); got != 700 {
		t.Fatalf("CurrentTokenUsage = %d, want 700", got)
	}
}

func TestTokenQuota_RaiseIsRaiseOnly(t *testing.T) {
	t.Parallel()
	s, _, rdb := newTokenQuotaService(t)
	ctx := context.Background()
	const project = int64(10)
	pk := PeriodKey("monthly")

	if err := s.RaiseTokens(ctx, project, "monthly", 50); err != nil {
		t.Fatalf("raise: %v", err)
	}
	if got, _ := rdb.Get(ctx, tokenQuotaKey(project, pk)).Int64(); got != 50 {
		t.Fatalf("counter = %d, want 50: a missing counter is seeded", got)
	}
	if err := s.RaiseTokens(ctx, project, "monthly", 20); err != nil {
		t.Fatalf("raise: %v", err)
	}
	if got, _ := rdb.Get(ctx, tokenQuotaKey(project, pk)).Int64(); got != 50 {
		t.Fatalf("counter = %d, want 50: the ledger total never lowers it", got)
	}
}
