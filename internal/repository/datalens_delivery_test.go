package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The delivery history of a schedule: every attempt is stored, only the
// newest are kept, and the list page can ask for each schedule's latest.

func checkScheduleDeliveries(t *testing.T, db *gorm.DB, base int64) {
	t.Helper()
	ctx := context.Background()
	repo := repository.NewDataLensRepository(db)
	record := func(scheduleID int64, status string, isTest bool) *model.DataLensScheduleDelivery {
		d := &model.DataLensScheduleDelivery{
			OrgID: 1, ScheduleID: scheduleID, IsTest: isTest, Status: status,
			Rows: 3, DurationMs: 12, Results: []byte(`[{"type":"email","target":"a@example.com","status":"` + status + `"}]`),
			CreatedAt: time.Now().UTC(),
		}
		require.NoError(t, repo.RecordScheduleDelivery(ctx, d))
		return d
	}

	kept, other := base+1, base+2
	var first *model.DataLensScheduleDelivery
	for i := 0; i < repository.ScheduleDeliveryKeep+3; i++ {
		d := record(kept, model.ScheduleDeliverySent, false)
		if i == 0 {
			first = d
		}
	}
	otherDelivery := record(other, model.ScheduleDeliveryFailed, true)

	// Only the newest ScheduleDeliveryKeep of a schedule are kept — and only
	// that schedule's rows are looked at.
	var count int64
	require.NoError(t, db.Model(&model.DataLensScheduleDelivery{}).Where("schedule_id = ?", kept).Count(&count).Error)
	assert.Equal(t, int64(repository.ScheduleDeliveryKeep), count)
	var gone int64
	require.NoError(t, db.Model(&model.DataLensScheduleDelivery{}).Where("id = ?", first.ID).Count(&gone).Error)
	assert.Zero(t, gone, "the oldest attempts are dropped")
	require.NoError(t, db.Model(&model.DataLensScheduleDelivery{}).Where("id = ?", otherDelivery.ID).Count(&count).Error)
	assert.Equal(t, int64(1), count, "another schedule's attempts are not touched")

	deliveries, err := repo.ListScheduleDeliveries(ctx, kept, 10)
	require.NoError(t, err)
	require.Len(t, deliveries, 10, "the limit is honoured")
	assert.Equal(t, model.ScheduleDeliverySent, deliveries[0].Status)
	assert.Contains(t, string(deliveries[0].Results), "a@example.com", "the per-channel outcome is stored as JSON")
	for i := 1; i < len(deliveries); i++ {
		assert.Greater(t, deliveries[i-1].ID, deliveries[i].ID, "newest first")
	}

	latest, err := repo.LatestScheduleDeliveries(ctx, []int64{kept, other, base + 3})
	require.NoError(t, err)
	assert.Equal(t, deliveries[0].ID, latest[kept].ID, "the newest attempt of the schedule")
	assert.Equal(t, otherDelivery.ID, latest[other].ID)
	assert.True(t, latest[other].IsTest)
	assert.Equal(t, model.ScheduleDeliveryFailed, latest[other].Status)
	_, attempted := latest[base+3]
	assert.False(t, attempted, "a schedule that never attempted a delivery is absent")

	latest, err = repo.LatestScheduleDeliveries(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, latest)
}

func TestScheduleDeliveries_SQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.DataLensScheduleDelivery{}))
	checkScheduleDeliveries(t, db, 0)
}

// The same on PostgreSQL, against the table migration 000133 creates: the
// JSONB column with its default, and the two subqueries.
func TestScheduleDeliveries_Postgres(t *testing.T) {
	pg := dialecttest.PG(t)
	db := openInZone(t, pg, "UTC")
	base := time.Now().UTC().UnixMilli()
	t.Cleanup(func() {
		_ = db.Exec("DELETE FROM datalens_schedule_deliveries WHERE schedule_id IN (?, ?)", base+1, base+2).Error
	})
	checkScheduleDeliveries(t, db, base)
}
