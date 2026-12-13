package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/model"
)

// An alert carries the organization it belongs to; only one of the three id
// columns says what it watches.
func TestBudgetAlertRepo_ListByTarget(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.BudgetAlert{}))
	repo := NewBudgetAlertRepo(db)
	ctx := context.Background()
	org, team, key, project := int64(1), int64(2), int64(3), int64(4)
	for _, alert := range []*model.BudgetAlert{
		{TeamID: &team, OrgID: &org, ThresholdPct: 50, WebhookURL: "http://example.com/hook"},
		{ProjectID: &project, OrgID: &org, ThresholdPct: 80, WebhookURL: "http://example.com/hook"},
		{KeyID: &key, ThresholdPct: 90, WebhookURL: "http://example.com/hook"},
	} {
		require.NoError(t, repo.Create(ctx, alert))
	}

	for scope, target := range map[string]int64{"project": project, "team": team, "key": key} {
		alerts, err := repo.ListByTarget(ctx, scope, target)
		require.NoError(t, err)
		require.Len(t, alerts, 1, "scope %s", scope)
		switch scope {
		case "project":
			assert.Equal(t, project, *alerts[0].ProjectID)
		case "team":
			assert.Equal(t, team, *alerts[0].TeamID)
		case "key":
			assert.Equal(t, key, *alerts[0].KeyID)
		}
	}

	// The organization scope finds nothing: org_id on the team and project
	// alerts is attribution, not a target.
	alerts, err := repo.ListByTarget(ctx, "org", org)
	require.NoError(t, err)
	assert.Empty(t, alerts)
}

func TestUsageLogRepo_SumProjectTokens(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	repo := NewUsageLogRepo(db)
	ctx := context.Background()
	project := int64(7)
	other := int64(8)
	since := time.Now().UTC().Add(-time.Hour)
	now := time.Now().UTC()
	for _, row := range []*model.UsageLog{
		{RequestID: "a", ProjectID: &project, InputTokens: 300, OutputTokens: 100, CreatedAt: now},
		{RequestID: "b", ProjectID: &project, InputTokens: 50, OutputTokens: 25, CreatedAt: now},
		{RequestID: "c", ProjectID: &other, InputTokens: 999, OutputTokens: 999, CreatedAt: now},
		{RequestID: "old", ProjectID: &project, InputTokens: 400, OutputTokens: 400, CreatedAt: since.Add(-time.Minute)},
	} {
		require.NoError(t, db.Create(row).Error)
	}
	tokens, err := repo.SumProjectTokens(ctx, project, since)
	require.NoError(t, err)
	assert.Equal(t, int64(475), tokens, "only this project's rows since the given moment")
}
