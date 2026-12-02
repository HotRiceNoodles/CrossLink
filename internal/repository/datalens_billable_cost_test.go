package repository

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestQuery_DualCostMetricsAndLegacyFallback(t *testing.T) {
	t.Parallel()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialect.NewSQLiteDialect(dialect.DBConfig{}))

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	name := func(v string) *string { return &v }
	rows := []model.DataLensDailyMetric{
		// Markup 2× model: upstream total_cost=10, customer total_billable_cost=20 across 4 requests / 2000 tokens.
		{OrgID: 1, AggLevel: "by_model", ModelName: name("markup-model"), DayBucket: day, RequestCount: 4, InputTokens: 1000, OutputTokens: 1000, TotalCost: 10, TotalBillableCost: 20},
		// Pre-000122 legacy aggregate row (total_billable_cost=0): billable_cost falls back to total_cost=8.
		{OrgID: 1, AggLevel: "by_model", ModelName: name("legacy-model"), DayBucket: day, RequestCount: 2, InputTokens: 1000, OutputTokens: 0, TotalCost: 8, TotalBillableCost: 0},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"model"},
		Metrics:     []string{"cost", "billable_cost", "cost_per_request", "billable_cost_per_request", "billable_cost_per_1k"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day",
		SortBy:      "model",
		SortOrder:   "asc",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 2)

	byModel := map[string]map[string]any{}
	for _, r := range res.Rows {
		byModel[r["model_name"].(string)] = r
	}

	m := byModel["markup-model"]
	assert.InDelta(t, 10.0, metricFloat(t, m["cost"]), 1e-9)
	assert.InDelta(t, 20.0, metricFloat(t, m["billable_cost"]), 1e-9)
	assert.InDelta(t, 2.5, metricFloat(t, m["cost_per_request"]), 1e-9)
	assert.InDelta(t, 5.0, metricFloat(t, m["billable_cost_per_request"]), 1e-9)
	assert.InDelta(t, 10.0, metricFloat(t, m["billable_cost_per_1k"]), 1e-9)

	leg := byModel["legacy-model"]
	assert.InDelta(t, 8.0, metricFloat(t, leg["cost"]), 1e-9)
	assert.InDelta(t, 8.0, metricFloat(t, leg["billable_cost"]), 1e-9, "legacy aggregate row falls back to total_cost")
	assert.InDelta(t, 4.0, metricFloat(t, leg["billable_cost_per_request"]), 1e-9)
}

func TestDataLensBillableCostMigration_AllDialectsPresent(t *testing.T) {
	t.Parallel()
	for _, d := range []string{"sqlite", "postgres", "mysql"} {
		for _, dir := range []string{"up", "down"} {
			p := filepath.Join("..", "..", "migrations", d, "000122_datalens_billable_cost."+dir+".sql")
			b, err := os.ReadFile(p)
			require.NoError(t, err, "missing %s", p)
			assert.NotEmpty(t, b, "empty %s", p)
		}
	}
}
