package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/model"
)

// start_date / end_date are calendar dates in the statistics timezone, while
// audit rows are stored in UTC: 2026-11-29 in UTC+8 is 2026-11-28T16:00Z to
// 2026-11-29T16:00Z. Read as UTC dates instead, the range would slide eight
// hours into the future.
func TestAuditLogRepo_DateRange_FollowsTheStatisticsTimezone(t *testing.T) {
	db, dia, cleanup := setupAuditSQLiteTestDB(t)
	defer cleanup()
	repo := NewAuditLogRepo(db, dia)
	SetStatsLocation(time.FixedZone("UTC+8", 8*3600))
	t.Cleanup(func() { SetStatsLocation(nil) })

	row := func(id int64, at time.Time) *model.AuditLog {
		return &model.AuditLog{ID: id, Username: "u", Action: "key:update", ResourceType: "key",
			ResourceID: "1", ResourceName: string(rune('a' + id - 1)), Status: "success", CreatedAt: at}
	}
	require.NoError(t, repo.CreateBatch(context.Background(), []*model.AuditLog{
		row(1, time.Date(2026, 11, 28, 15, 30, 0, 0, time.UTC)), // 11-28 23:30: the day before
		row(2, time.Date(2026, 11, 28, 16, 30, 0, 0, time.UTC)), // 11-29 00:30
		row(3, time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)),  // 11-29 00:00: first instant of the day
		row(4, time.Date(2026, 11, 29, 15, 59, 0, 0, time.UTC)), // 11-29 23:59
		row(5, time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)),  // 11-30 00:00: first instant of the next day
	}))

	day := AuditFilter{StartDate: "2026-11-29", EndDate: "2026-11-29"}
	_, total, err := repo.List(context.Background(), day)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total, "only the rows of 11-29 in UTC+8")

	st, err := repo.Stats(context.Background(), day)
	require.NoError(t, err)
	assert.EqualValues(t, 3, st.Total, "the stats overview reads the same range")
}
