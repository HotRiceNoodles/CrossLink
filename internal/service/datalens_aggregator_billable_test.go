package service

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 3A regression: hourly and daily DataLens rollups must aggregate both
// upstream cost (total_cost) and customer-billable cost (total_billable_cost,
// falling back to cost for legacy rows where billable_cost == 0).
func TestDataLensAggregator_PopulatesTotalBillableCost(t *testing.T) {
	t.Parallel()

	db := newAggSQLite(t)
	dia := dialect.NewSQLiteDialect(dialect.DBConfig{})
	agg := NewDataLensAggregatorService(db, dia, config.DataLensConfig{
		Agg: config.DataLensAggConfig{BackfillDays: 1},
	})

	orgID := int64(1)
	yesterday := time.Now().UTC().AddDate(0, 0, -1)
	ts := time.Date(yesterday.Year(), yesterday.Month(), yesterday.Day(), 10, 15, 0, 0, time.UTC)

	rows := []model.UsageLog{
		{RequestID: "dlb-1", OrgID: &orgID, ModelRequested: "gpt-4o", RouteType: "openai", InputTokens: 100, OutputTokens: 50, Cost: 10, BillableCost: 25, StatusCode: 200, CreatedAt: ts},
		{RequestID: "dlb-2", OrgID: &orgID, ModelRequested: "gpt-4o", RouteType: "openai", InputTokens: 100, OutputTokens: 50, Cost: 4, BillableCost: 0, StatusCode: 200, CreatedAt: ts.Add(time.Minute)},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}

	ctx := context.Background()
	agg.backfill(ctx)
	require.NoError(t, agg.AggregateOnce(ctx))

	var hourly model.DataLensHourlyMetric
	require.NoError(t, db.Where("agg_level = 'global'").First(&hourly).Error)
	assert.InDelta(t, 14.0, hourly.TotalCost, 1e-9)
	assert.InDelta(t, 29.0, hourly.TotalBillableCost, 1e-9, "25 (billable) + 4 (legacy fallback)")

	var daily model.DataLensDailyMetric
	require.NoError(t, db.Where("agg_level = 'global'").First(&daily).Error)
	assert.InDelta(t, 14.0, daily.TotalCost, 1e-9)
	assert.InDelta(t, 29.0, daily.TotalBillableCost, 1e-9)
}
