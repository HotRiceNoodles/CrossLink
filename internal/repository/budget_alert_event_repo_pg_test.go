package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// The event repository on the real schema: the window function behind
// LastEventsByAlert and the JSONB channels column must behave on PostgreSQL,
// where the migration chain (000138) built the table.
func TestBudgetAlertEventRepo_PGListAndLastEvents(t *testing.T) {
	p := dialecttest.PG(t) // not parallel: dialecttest.PG moves the process cwd
	db := p.DB
	repo := NewBudgetAlertEventRepo(db)
	ctx := context.Background()

	orgA := int64(2)
	base := time.Now().UTC().Add(-time.Hour)
	channels, err := json.Marshal([]model.ChannelResult{
		{Type: "webhook", Target: "https://oapi.dingtalk.com/robot/send", Status: "sent"},
		{Type: "email", Target: "ops@example.com", Status: "failed", Error: "email: SMTP not configured"},
	})
	require.NoError(t, err)
	seed := func(alertID int64, orgID *int64, status string, at time.Time) {
		require.NoError(t, repo.CreateEvent(ctx, &model.BudgetAlertEvent{
			AlertID: alertID, OrgID: orgID, Scope: "team", TargetID: 7,
			ThresholdPct: 80, Spent: 1, Budget: 2, UsagePct: 50,
			PeriodType: "monthly", PeriodKey: "2026-12",
			Level: "budget_warning", Channels: datatypes.JSON(channels),
			Status: status, DurationMs: 7, CreatedAt: at,
		}))
	}
	seed(1, &orgA, "sent", base)
	seed(1, &orgA, "partial", base.Add(time.Minute))
	seed(2, &orgA, "failed", base.Add(2*time.Minute))
	seed(3, nil, "sent", base.Add(3*time.Minute))

	// Filters and paging on the real column types.
	events, total, err := repo.ListEvents(ctx, BudgetAlertEventFilter{OrgAll: true, Status: "partial"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, events, 1)
	var results []model.ChannelResult
	require.NoError(t, json.Unmarshal(events[0].Channels, &results))
	require.Len(t, results, 2, "the JSONB channels round-trip")
	assert.Equal(t, "webhook", results[0].Type)

	events, total, err = repo.ListEvents(ctx, BudgetAlertEventFilter{OrgAll: true, Page: 1, PageSize: 3})
	require.NoError(t, err)
	assert.EqualValues(t, 4, total)
	require.Len(t, events, 3)
	assert.EqualValues(t, 3, events[0].AlertID, "newest first")

	_, total, err = repo.ListEvents(ctx, BudgetAlertEventFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total, "org_id IS NULL rows only")

	// One query returns each alert's newest event.
	last, err := repo.LastEventsByAlert(ctx, []int64{1, 2, 3})
	require.NoError(t, err)
	require.Len(t, last, 3)
	assert.Equal(t, "partial", last[1].Status)
	assert.Equal(t, "failed", last[2].Status)
	assert.Equal(t, "sent", last[3].Status)
}
