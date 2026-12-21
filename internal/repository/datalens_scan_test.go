package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A SQLite value's type is per value: a zero cost is INTEGER 0, a real cost is
// REAL. gorm's map scan typed every row from the first row, so a zero-cost
// group listed first made a later group's 1.5 fail the whole query with
// "converting driver.Value type float64 to a int64". Every row now carries its
// own type.
func TestQuery_FirstRowZeroDoesNotTypeLaterRows(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialecttest.SQLite())

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	name := func(v string) *string { return &v }
	for _, r := range []model.DataLensDailyMetric{
		// Sorted first: every derived value here is an integer 0.
		{OrgID: 1, AggLevel: "by_model", ModelName: name("a-free"), DayBucket: day, RequestCount: 4, InputTokens: 100, OutputTokens: 10},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("b-paid"), DayBucket: day,
			RequestCount: 4, InputTokens: 100, OutputTokens: 10, ErrorCount: 1, TotalCost: 1.5, TotalLatencyMs: 1501, LatencySamples: 4},
	} {
		require.NoError(t, db.Create(&r).Error)
	}

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"model"},
		Metrics:     []string{"requests", "cost", "cost_per_1k", "cost_per_request", "error_rate", "avg_latency"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day",
		SortBy:      "model",
		SortOrder:   "asc",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 2)

	free, paid := res.Rows[0], res.Rows[1]
	assert.Equal(t, "a-free", free["model_name"])
	assert.Equal(t, "b-paid", paid["model_name"])
	for _, m := range []string{"cost", "cost_per_1k", "cost_per_request", "error_rate", "avg_latency"} {
		assert.Zero(t, metricFloat(t, free[m]), "%s of the free model", m)
	}
	assert.InDelta(t, 1.5, metricFloat(t, paid["cost"]), 1e-9)
	assert.InDelta(t, 1.5/110*1000, metricFloat(t, paid["cost_per_1k"]), 1e-9)
	assert.InDelta(t, 1.5/4, metricFloat(t, paid["cost_per_request"]), 1e-9)
	assert.InDelta(t, 0.25, metricFloat(t, paid["error_rate"]), 1e-9)
	assert.InDelta(t, 375.25, metricFloat(t, paid["avg_latency"]), 1e-9)
	assert.EqualValues(t, 4, paid["requests"], "integer sums stay integers")

	// Reversed order: the REAL row first must not type the integer-0 row either.
	res, err = s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"model"},
		Metrics:     []string{"cost", "error_rate"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day",
		SortBy:      "model",
		SortOrder:   "desc",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 2)
	assert.InDelta(t, 1.5, metricFloat(t, res.Rows[0]["cost"]), 1e-9)
	assert.Zero(t, metricFloat(t, res.Rows[1]["cost"]))
}

// scanMaps decodes what the driver hands over instead of typing by the first
// row: text columns come back as strings, metric text as numbers, NULLs are
// left out, and nothing is shared between rows.
func TestScanMaps_PerRowValues(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	// A literal query whose column values are REAL, INTEGER, REAL in that order.
	rows, err := scanMaps(context.Background(), db,
		"SELECT 1.5 AS m, 'x' AS t, NULL AS n UNION ALL SELECT 2, 'y', 'filled' UNION ALL SELECT 3.5, 'z', NULL",
		nil, []ColumnMeta{{Key: "m", Type: "metric"}})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Len(t, rows[0], 2, "NULL column is left out")
	assert.InDelta(t, 1.5, metricFloat(t, rows[0]["m"]), 1e-12)
	assert.Equal(t, "x", rows[0]["t"])
	assert.EqualValues(t, 2, rows[1]["m"], "an integer in a REAL column keeps its own type")
	assert.Equal(t, "y", rows[1]["t"])
	assert.Equal(t, "filled", rows[1]["n"])
	assert.InDelta(t, 3.5, metricFloat(t, rows[2]["m"]), 1e-12)
	assert.Equal(t, "z", rows[2]["t"])
	assert.NotContains(t, rows[2], "n")

	// Metric text (how PostgreSQL NUMERIC arrives through the driver's generic path) is parsed.
	rows, err = scanMaps(context.Background(), db, "SELECT '0.3750000000000000' AS r, '12' AS c", nil,
		[]ColumnMeta{{Key: "r", Type: "metric"}, {Key: "c", Type: "metric"}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.InDelta(t, 0.375, rows[0]["r"].(float64), 1e-12)
	assert.EqualValues(t, 12, rows[0]["c"])

	// Non-metric text stays text.
	rows, err = scanMaps(context.Background(), db, "SELECT '007' AS key", nil, []ColumnMeta{{Key: "key", Type: "dimension"}})
	require.NoError(t, err)
	assert.Equal(t, "007", rows[0]["key"])
}

// The bucket is moved to the statistics time zone only when it is a time:
// SQLite hands it over as text, which already names the day.
func TestScanMaps_TimeBucketInTheStatisticsZone(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	SetStatsLocation(time.FixedZone("sim", 8*60*60))
	t.Cleanup(func() { SetStatsLocation(nil) })

	rows, err := scanMaps(context.Background(), db, "SELECT '2026-11-20' AS time_bucket", nil,
		[]ColumnMeta{{Key: "time_bucket", Type: "time"}})
	require.NoError(t, err)
	assert.Equal(t, "2026-11-20", rows[0]["time_bucket"])

	// 16:00 UTC is already the next day in the zone.
	moved, ok := bucketInStatsZone(time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)).(time.Time)
	require.True(t, ok)
	assert.Equal(t, "2026-12-13T00:00:00+08:00", moved.Format(time.RFC3339))
}

// Preset ranges ("this_month", "last_month", rolling windows) follow
// statsLocation(): at 01:00 on Dec 1 in UTC+8 (still Nov 30 in UTC),
// this_month is December and last_month is November.
func TestResolveTimeRange_UsesStatsLocation(t *testing.T) {
	shanghai := time.FixedZone("UTC+8", 8*3600)
	SetStatsLocation(shanghai)
	t.Cleanup(func() { SetStatsLocation(nil) })

	// 2026-12-01 01:00+08:00 == 2026-11-30 17:00Z
	now := time.Date(2026, 12, 1, 1, 0, 0, 0, shanghai)

	start, end, err := resolveTimeRangeAt(&TimeRange{Type: "preset", Preset: "this_month"}, now)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-01T00:00:00+08:00", start.Format(time.RFC3339))
	assert.Equal(t, now, end)

	start, end, err = resolveTimeRangeAt(&TimeRange{Type: "preset", Preset: "last_month"}, now)
	require.NoError(t, err)
	assert.Equal(t, "2026-11-01T00:00:00+08:00", start.Format(time.RFC3339))
	assert.Equal(t, "2026-12-01T00:00:00+08:00", end.Format(time.RFC3339))

	start, end, err = resolveTimeRangeAt(&TimeRange{Type: "preset", Preset: "last_7d"}, now)
	require.NoError(t, err)
	assert.Equal(t, "2026-11-24T01:00:00+08:00", start.Format(time.RFC3339))
	assert.Equal(t, now, end)

	// Default (no stats location override) still uses the provided now's zone.
	SetStatsLocation(nil)
	utcNow := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)
	start, end, err = resolveTimeRangeAt(&TimeRange{Type: "preset", Preset: "this_month"}, utcNow)
	require.NoError(t, err)
	assert.Equal(t, "2026-11-01T00:00:00Z", start.Format(time.RFC3339))
	assert.Equal(t, utcNow, end)
}
