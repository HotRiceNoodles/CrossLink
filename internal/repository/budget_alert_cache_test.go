package repository

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// countQueries counts the SELECTs the handle issues from here on.
func countQueries(db *gorm.DB) *int64 {
	var n int64
	err := db.Callback().Query().After("gorm:query").Register("test:count", func(*gorm.DB) {
		atomic.AddInt64(&n, 1)
	})
	if err != nil {
		panic(err)
	}
	return &n
}

func TestBudgetAlertRepo_ListByTargetIsCachedBetweenWrites(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.BudgetAlert{}))
	repo := NewBudgetAlertRepo(db)
	ctx := context.Background()
	key := int64(3)
	queries := countQueries(db)

	alert := &model.BudgetAlert{KeyID: &key, ThresholdPct: 50, WebhookURL: "http://example.com/hook"}
	require.NoError(t, repo.Create(ctx, alert))

	// A target with no alert is answered from the cache too.
	misses, err := repo.ListByTarget(ctx, "key", 999)
	require.NoError(t, err)
	require.Empty(t, misses)

	for i := 0; i < 5; i++ {
		alerts, err := repo.ListByTarget(ctx, "key", key)
		require.NoError(t, err)
		require.Len(t, alerts, 1)
	}
	assert.EqualValues(t, 2, atomic.LoadInt64(queries), "one query per target, however many checks")

	// A write through this repo is seen at once.
	alert.ThresholdPct = 80
	require.NoError(t, repo.Update(ctx, alert))
	alerts, err := repo.ListByTarget(ctx, "key", key)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	assert.EqualValues(t, 80, alerts[0].ThresholdPct)

	// A firing is seen at once too.
	require.NoError(t, repo.MarkTriggered(ctx, alert.ID))
	alerts, err = repo.ListByTarget(ctx, "key", key)
	require.NoError(t, err)
	require.NotNil(t, alerts[0].LastTriggeredAt)

	require.NoError(t, repo.Delete(ctx, alert.ID))
	alerts, err = repo.ListByTarget(ctx, "key", key)
	require.NoError(t, err)
	assert.Empty(t, alerts)
}

func TestBudgetAlertRepo_ListByTargetSeesOutsideWritesWithinTTL(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.BudgetAlert{}))
	repo := NewBudgetAlertRepo(db)
	repo.alertTTL = 20 * time.Millisecond
	ctx := context.Background()
	key := int64(3)

	alert := &model.BudgetAlert{KeyID: &key, ThresholdPct: 50, WebhookURL: "http://example.com/hook"}
	require.NoError(t, repo.Create(ctx, alert))
	alerts, err := repo.ListByTarget(ctx, "key", key)
	require.NoError(t, err)
	require.EqualValues(t, 50, alerts[0].ThresholdPct)

	// A write made elsewhere — another instance, or another repo object on
	// the same database: the cached answer stands until it expires.
	require.NoError(t, db.Model(&model.BudgetAlert{}).Where("id = ?", alert.ID).Update("threshold_pct", 90).Error)
	alerts, err = repo.ListByTarget(ctx, "key", key)
	require.NoError(t, err)
	assert.EqualValues(t, 50, alerts[0].ThresholdPct, "still the cached answer")

	time.Sleep(60 * time.Millisecond)
	alerts, err = repo.ListByTarget(ctx, "key", key)
	require.NoError(t, err)
	assert.EqualValues(t, 90, alerts[0].ThresholdPct, "read again once the cache entry expired")
}
