package repository

import (
	"context"
	"testing"

	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A replay batch mixes rows that carry a value in a column with a database default (a request
// that failed upstream carries upstream_status and attempts) with rows that do not. In one
// multi-values statement GORM fills the latter with a bare DEFAULT, which PostgreSQL accepts and
// SQLite does not: on SQLite the whole batch stayed in the spill and was retried forever.
func TestUsageLogRepo_CreateBatchKeepsMixedRowsOnSQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	repo := NewUsageLogRepo(db)
	ctx := context.Background()

	status, firstMs := 502, 812
	images := int64(2)
	id := func(s string) *string { return &s }
	rows := []*model.UsageLog{
		{EventID: id("ev-plain"), RouteType: "chat", ModelRequested: "m", ModelUsed: "m", StatusCode: 200, ReasoningTokens: 7},
		{EventID: id("ev-upstream-failed"), RouteType: "chat", ModelRequested: "m", ModelUsed: "m", StatusCode: 502, UpstreamStatus: &status, FirstTokenMs: &firstMs, Attempts: datatypes.JSON(`[{"provider":"p"}]`), ToolsUsed: datatypes.JSON(`["a"]`), ImageCount: &images},
		{EventID: id("ev-refused"), RouteType: "chat", ModelRequested: "m", ModelUsed: "m", StatusCode: 429},
	}
	require.NoError(t, repo.CreateBatch(ctx, rows))

	var stored []model.UsageLog
	require.NoError(t, db.Order("event_id").Find(&stored).Error)
	require.Len(t, stored, 3)
	byID := map[string]model.UsageLog{}
	for _, row := range stored {
		byID[*row.EventID] = row
	}
	failed := byID["ev-upstream-failed"]
	assert.Equal(t, 502, *failed.UpstreamStatus, "the row that carried a value keeps it")
	assert.Equal(t, int64(2), *failed.ImageCount)
	assert.Equal(t, 812, *failed.FirstTokenMs)
	assert.Nil(t, byID["ev-plain"].UpstreamStatus, "the row that carried none is stored, not defaulted away")
	assert.Equal(t, 7, byID["ev-plain"].ReasoningTokens)
	assert.EqualValues(t, 429, byID["ev-refused"].StatusCode)

	// a replay of the same batch is a no-op: the rows are durably present
	require.NoError(t, repo.CreateBatch(ctx, rows))
	var n int64
	require.NoError(t, db.Model(&model.UsageLog{}).Count(&n).Error)
	assert.EqualValues(t, 3, n)
}

// Legacy rows (no event id) take the plain path; they can be mixed with the others in one round.
func TestUsageLogRepo_CreateBatchMixedWithLegacyRowsOnSQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	repo := NewUsageLogRepo(db)

	status := 500
	rows := []*model.UsageLog{
		{EventID: ptr("ev-with-id"), RouteType: "chat", ModelRequested: "m", ModelUsed: "m", StatusCode: 200},
		{RouteType: "chat", ModelRequested: "m", ModelUsed: "m", StatusCode: 500, UpstreamStatus: &status},
	}
	require.NoError(t, repo.CreateBatch(context.Background(), rows))
	var n int64
	require.NoError(t, db.Model(&model.UsageLog{}).Count(&n).Error)
	assert.EqualValues(t, 2, n)
}

func ptr(s string) *string { return &s }
