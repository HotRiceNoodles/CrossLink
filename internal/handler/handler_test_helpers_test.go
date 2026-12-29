package handler

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Fixtures shared by the handler tests: a resolver that puts one mapping row
// in front of any provider, a usage service writing into an in-memory sqlite
// table, and a wait for the rows its worker pool writes.

// stubProviderModelRepo satisfies router.ProviderModelRepo without a DB.
type stubProviderModelRepo struct {
	data map[string][]model.ProviderModel
}

func (m *stubProviderModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	return m.data[name], nil
}

var usageSvcDBSeq atomic.Int64

// newUsageSvc returns a UsageService writing into an in-memory sqlite table of
// the test's own. The database is named, so neither another test nor a usage
// writer a finished test left behind can write into it; shared cache keeps the
// rows written from background goroutines visible to the test's reads.
func newUsageSvc(t *testing.T) (*service.UsageService, *gorm.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:usage_logs_%d?mode=memory&cache=shared", usageSvcDBSeq.Add(1))
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), PrepareStmt: false})
	if err != nil {
		t.Fatalf("open gorm: %v", err)
	}
	if err := db.AutoMigrate(&model.UsageLog{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return service.NewUsageService(repository.NewUsageLogRepo(db)), db
}

// waitForUsageRows polls the usage table until at least n rows exist.
func waitForUsageRows(t *testing.T, db *gorm.DB, n int) []model.UsageLog {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var rows []model.UsageLog
		db.Order("id").Find(&rows)
		if len(rows) >= n {
			return rows
		}
		time.Sleep(10 * time.Millisecond)
	}
	var rows []model.UsageLog
	db.Order("id").Find(&rows)
	t.Fatalf("timed out waiting for %d usage rows, got %d", n, len(rows))
	return nil
}

// newUsageSvcWithLines is newUsageSvc on a database that also has the
// billing-lines table: a row written through it takes its lines with it, the
// way a deployed gateway's does. In the merged enterprise tree the overlay's
// handler tests use it too.
func newUsageSvcWithLines(t *testing.T) (*service.UsageService, *gorm.DB) {
	t.Helper()
	svc, db := newUsageSvc(t)
	if err := db.AutoMigrate(&model.UsageBillingLine{}); err != nil {
		t.Fatalf("migrate billing lines: %v", err)
	}
	return svc, db
}

// linesOfUsageRow waits for the usage row of requestID and returns its lines.
// It fails when the row has none.
func linesOfUsageRow(t *testing.T, db *gorm.DB, requestID string) []model.UsageBillingLine {
	t.Helper()
	var row model.UsageLog
	if err := db.Where("request_id = ?", requestID).First(&row).Error; err != nil {
		t.Fatalf("usage row %s: %v", requestID, err)
	}
	if row.EventID == nil {
		t.Fatalf("usage row %s has no event id", requestID)
	}
	var lines []model.UsageBillingLine
	if err := db.Where("event_id = ?", *row.EventID).Order("line_no").Find(&lines).Error; err != nil {
		t.Fatalf("billing lines of %s: %v", requestID, err)
	}
	if len(lines) == 0 {
		t.Fatalf("usage row %s (cost %v) has no billing lines", requestID, row.Cost)
	}
	return lines
}

// assertLinesAddUpTo is the rule the lines are held to: their supplier amounts
// add up to the row's cost and their customer amounts to its billable cost,
// to the unit, and none of them is the unattributed remainder.
func assertLinesAddUpTo(t *testing.T, row *model.UsageLog, lines []model.UsageBillingLine) {
	t.Helper()
	var supplier, customer float64
	for _, l := range lines {
		if l.Meter == model.BillingMeterUnattributed {
			t.Errorf("line %d is unattributed: the meters do not explain the cost", l.LineNo)
		}
		supplier += l.SupplierAmount
		customer += l.CustomerAmount
	}
	if diff := supplier - row.Cost; diff > 1e-8 || diff < -1e-8 {
		t.Errorf("supplier amounts add up to %.10f, the row's cost is %.10f", supplier, row.Cost)
	}
	if diff := customer - row.BillableCost; diff > 1e-8 || diff < -1e-8 {
		t.Errorf("customer amounts add up to %.10f, the row's billable cost is %.10f", customer, row.BillableCost)
	}
}

// newImageTestResolverFor registers ANY provider under a single mapping row
// (model "test-model" → provider "fake-image"), so a handler's Resolve goes
// through the normal path with the given ExtraConfig on the mapping.
func newImageTestResolverFor(t *testing.T, extraCfg string, prov provider.Provider) *routerpkg.Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("fake-image", prov)
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{
		"test-model": {{
			ID:            1,
			ProviderModel: "img-1",
			Weight:        1,
			Status:        1,
			ExtraConfig:   datatypes.JSON(extraCfg),
			Provider:      model.Provider{ID: 1, Name: "fake-image", Status: 1},
		}},
	}}
	return routerpkg.NewResolver(reg, repo, provider.NewHealthTracker(),
		map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
		nil, nil, nil, nil)
}
