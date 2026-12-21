package repository

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On PostgreSQL, two replicas ticking on the same due schedule race on
// ClaimDueSchedule's conditional UPDATE: strictly one wins the claim, and the
// other sees RowsAffected == 0. Same for StartSchedule on a NULL next_run_at.
func TestDataLensRepository_ClaimAndStartAreAtomicOnPostgres(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	repo := NewDataLensRepository(db)
	ctx := context.Background()

	require.NoError(t, db.Exec("INSERT INTO organizations (id, name, display_name, status, created_at, updated_at) VALUES (91, 'claim-org', 'claim', 1, now(), now()) ON CONFLICT DO NOTHING").Error)
	role := model.Role{Name: "claim-role", DisplayName: "claim"}
	require.NoError(t, db.Create(&role).Error)
	user := model.User{Username: "claim-user", DisplayName: "claim", PasswordHash: "x", RoleID: role.ID}
	require.NoError(t, db.Create(&user).Error)
	report := model.DataLensReport{OrgID: 91, UserID: user.ID, Name: "claim-report", Type: "custom", Scope: "private", Config: "{}", Version: 1}
	require.NoError(t, db.Create(&report).Error)

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	due := time.Now().In(shanghai).Add(-time.Minute).Truncate(time.Microsecond)
	sched := &model.DataLensSchedule{
		OrgID: 91, UserID: user.ID, Name: "pg-due", ReportID: report.ID,
		Cron: "0 9 * * *", Timezone: "Asia/Shanghai", Channels: "[]", Enabled: true, NextRunAt: &due,
	}
	require.NoError(t, repo.CreateSchedule(ctx, sched))
	t.Cleanup(func() {
		_ = db.Exec("DELETE FROM datalens_schedules WHERE id = ?", sched.ID).Error
		_ = db.Exec("DELETE FROM datalens_reports WHERE id = ?", report.ID).Error
	})

	// Eight concurrent callers race to claim the same due instant.
	const racers = 8
	var wins int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := repo.ClaimDueSchedule(ctx, sched.ID, due, due.Add(24*time.Hour))
			if err == nil && ok {
				atomic.AddInt32(&wins, 1)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int32(1), wins, "strictly one replica wins ClaimDueSchedule")

	// MarkScheduleRun stamps last_run_at without touching next_run_at.
	ranAt := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, repo.MarkScheduleRun(ctx, sched.ID, ranAt))
	got, err := repo.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	require.NotNil(t, got.LastRunAt)
	assert.WithinDuration(t, ranAt, *got.LastRunAt, time.Second)
	require.NotNil(t, got.NextRunAt)
	assert.WithinDuration(t, due.Add(24*time.Hour), *got.NextRunAt, time.Second)

	// Same race on StartSchedule for a schedule with NULL next_run_at.
	fresh := &model.DataLensSchedule{
		OrgID: 91, UserID: user.ID, Name: "pg-null", ReportID: report.ID,
		Cron: "0 9 * * *", Timezone: "Asia/Shanghai", Channels: "[]", Enabled: true, NextRunAt: nil,
	}
	require.NoError(t, repo.CreateSchedule(ctx, fresh))
	t.Cleanup(func() { _ = db.Exec("DELETE FROM datalens_schedules WHERE id = ?", fresh.ID).Error })

	var startWins int32
	start2 := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			ok, err := repo.StartSchedule(ctx, fresh.ID, due.Add(24*time.Hour))
			if err == nil && ok {
				atomic.AddInt32(&startWins, 1)
			}
		}()
	}
	close(start2)
	wg.Wait()
	assert.Equal(t, int32(1), startWins, "strictly one replica wins StartSchedule")
}
