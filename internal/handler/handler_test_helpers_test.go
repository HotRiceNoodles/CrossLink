package handler

import (
	"context"
	"database/sql"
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
//
// newUsageSvc opens the shared-cache in-memory database, so tests that call it
// must not run in parallel with each other: they would share one table.

// stubProviderModelRepo satisfies router.ProviderModelRepo without a DB.
type stubProviderModelRepo struct {
	data map[string][]model.ProviderModel
}

func (m *stubProviderModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	return m.data[name], nil
}

// newUsageSvc returns a UsageService writing into an in-memory sqlite table.
// A single shared connection is used so the writes from background goroutines
// are visible to the test's reads.
func newUsageSvc(t *testing.T) (*service.UsageService, *gorm.DB) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), PrepareStmt: false})
	if err != nil {
		t.Fatalf("open gorm: %v", err)
	}
	db.Exec("DROP TABLE IF EXISTS usage_logs")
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
