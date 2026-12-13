package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
)

// Wave 1 segment 2: the hourly round converges a project's two counters —
// the money budget through the same path as teams and keys, the token quota
// through a raise to the ledger total that only the lease holder may write.
func TestCalibrateProjects_ConvergesBudgetAndTokenQuota(t *testing.T) {
	cal, _, rdb, db := newCalTargetHarness(t)
	if err := db.AutoMigrate(&model.Project{}); err != nil {
		t.Fatal(err)
	}
	const project = int64(51)
	if err := db.Create(&model.Project{
		ID: project, OrgID: 1, Name: "p51", BudgetLimit: 100, BudgetPeriod: "monthly",
		TokenQuotaLimit: 100000, TokenQuotaPeriod: "monthly",
	}).Error; err != nil {
		t.Fatal(err)
	}
	// A project without limits is left alone.
	db.Create(&model.Project{ID: 52, OrgID: 1, Name: "p52"})

	now := time.Now().UTC().Add(-time.Minute)
	pid := project
	for i := 0; i < 3; i++ {
		row := model.UsageLog{
			RequestID: fmt.Sprintf("p-%06d", i), ProjectID: &pid, Cost: 2, BillableCost: 2, Currency: "CNY",
			RouteType: "openai", StatusCode: 200, CreatedAt: now, InputTokens: 300, OutputTokens: 100,
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	token, release, err := cal.acquireCalibrationLock(context.Background())
	if err != nil || release == nil {
		t.Fatalf("lock: %v", err)
	}
	defer release()
	if err := cal.calibrateProjects(context.Background(), token); err != nil {
		t.Fatalf("calibrateProjects: %v", err)
	}

	ctx := context.Background()
	pk := PeriodKey("monthly")
	if got, _ := rdb.Get(ctx, fmt.Sprintf("budget:project:%d:%s", project, pk)).Float64(); got != 6.0 {
		t.Fatalf("budget counter = %v, want 6.0 (3 rows × 2)", got)
	}
	if got, _ := rdb.Get(ctx, tokenQuotaKey(project, pk)).Int64(); got != 1200 {
		t.Fatalf("token counter = %d, want 1200 (3 rows × 400)", got)
	}
	var snapshot model.BudgetSnapshot
	if err := db.Where("target_type = ? AND target_id = ?", "project", project).First(&snapshot).Error; err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.Spent != 6 || snapshot.Budget != 100 {
		t.Fatalf("snapshot = spent %v budget %v, want 6 / 100", snapshot.Spent, snapshot.Budget)
	}
	if rdb.Exists(ctx, fmt.Sprintf("budget:project:52:%s", pk)).Val() == 1 {
		t.Fatal("a project without a budget got a counter")
	}
}

func TestRaiseTokenQuota_OnlyTheLeaseHolderWrites(t *testing.T) {
	cal, _, rdb, db := newCalTargetHarness(t)
	if err := db.AutoMigrate(&model.Project{}, &model.UsageLog{}); err != nil {
		t.Fatal(err)
	}
	pid := int64(61)
	db.Create(&model.UsageLog{RequestID: "q-1", ProjectID: &pid, Cost: 1, BillableCost: 1, Currency: "CNY",
		RouteType: "openai", StatusCode: 200, CreatedAt: time.Now().UTC().Add(-time.Minute), InputTokens: 10, OutputTokens: 5})

	ctx := context.Background()
	pk := PeriodKey("monthly")
	rdb.Set(ctx, tokenQuotaKey(pid, pk), 5, 0)
	cal.raiseTokenQuota(ctx, "not-the-lease-token", pid, "monthly")
	if got, _ := rdb.Get(ctx, tokenQuotaKey(pid, pk)).Int64(); got != 5 {
		t.Fatalf("counter = %d, want 5: a stale holder must not write", got)
	}
}
