package middleware

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
)

func newProjectCacheForTest(t *testing.T) (*ProjectCache, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	if err := gdb.AutoMigrate(&model.Project{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	gdb.Create(&model.Project{ID: 801, OrgID: 1, Name: "p801", BudgetLimit: 100, BudgetPeriod: "monthly", TokenQuotaLimit: 5000})
	return NewProjectCache(repository.NewProjectRepo(gdb), context.Background()), gdb
}

func expireProjectEntry(pc *ProjectCache, id int64) {
	pc.mu.Lock()
	if e, ok := pc.items[id]; ok {
		e.expiresAt = time.Now().Add(-time.Second)
	}
	pc.mu.Unlock()
}

func TestProjectCache_FreshStaleUnavailable(t *testing.T) {
	t.Parallel()
	pc, gdb := newProjectCacheForTest(t)

	project, mode := pc.GetSafe(context.Background(), 801)
	if mode != CacheModeFresh || project == nil || project.TokenQuotaLimit != 5000 {
		t.Fatalf("first lookup = (%v, %q), want the row, fresh", project, mode)
	}

	// Expired, DB reachable: refreshed.
	expireProjectEntry(pc, 801)
	if _, mode := pc.GetSafe(context.Background(), 801); mode != CacheModeFresh {
		t.Fatalf("expired + db up mode = %q, want fresh", mode)
	}

	// Expired, DB down, snapshot recent: last known good is still enforced.
	expireProjectEntry(pc, 801)
	sqlDB, _ := gdb.DB()
	_ = sqlDB.Close() // test teardown
	project, mode = pc.GetSafe(context.Background(), 801)
	if mode != CacheModeStaleLKG || project == nil || project.BudgetLimit != 100 {
		t.Fatalf("expired + db down = (%v, %q), want the snapshot, stale_lkg", project, mode)
	}

	// Never seen and DB down: nothing to enforce against.
	if project, mode := pc.GetSafe(context.Background(), 802); mode != CacheModeUnavailable || project != nil {
		t.Fatalf("cold + db down = (%v, %q), want unavailable", project, mode)
	}
}

func TestProjectCache_MissingProjectIsAnAnswer(t *testing.T) {
	t.Parallel()
	pc, _ := newProjectCacheForTest(t)

	// A key may still point at a deleted project; that is not an outage.
	if project, mode := pc.GetSafe(context.Background(), 999); mode != CacheModeFresh || project != nil {
		t.Fatalf("missing project = (%v, %q), want (nil, fresh)", project, mode)
	}
}
