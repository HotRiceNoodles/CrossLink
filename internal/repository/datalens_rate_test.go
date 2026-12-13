package repository

import (
	"context"
	"fmt"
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

// Every rate and average metric divides two integer sums. The old CAST(... AS
// DECIMAL) numerator is still an INTEGER on SQLite, so each rate below 100%
// truncated to 0 and io_ratio to its floor; the averages divided INTEGERs
// outright. The "* 1.0" numerator divides for real on all three dialects. The
// fixture counts make every quotient a non-integer.
func TestQuery_Rates_DivideOnSQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialecttest.SQLite())

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	// 8 requests: 3 errors, 1 fallback, 2 retries, 5 guardrail blocks, 7 response-cache
	// hits; 900 input / 400 output tokens, 300 of the input read from the prompt cache;
	// 9877 ms of latency and 3211 ms to first token over the same 8 samples.
	require.NoError(t, db.Create(&model.DataLensDailyMetric{
		OrgID: 1, AggLevel: "global", DayBucket: day,
		RequestCount: 8, ErrorCount: 3, FallbackCount: 1, RetryCount: 2, GuardrailBlocks: 5, CacheHits: 7,
		InputTokens: 900, OutputTokens: 400, CacheReadTokens: 300,
		TotalLatencyMs: 9877, LatencySamples: 8, TotalFirstTokenMs: 3211, FirstTokenSamples: 8,
	}).Error)
	// A rollup row with no traffic: every rate is 0 — not NULL, not a division error.
	require.NoError(t, db.Create(&model.DataLensDailyMetric{
		OrgID: 1, AggLevel: "global", DayBucket: day.AddDate(0, 0, 1),
	}).Error)

	// A query carries at most 6 metrics (validateQueryParams), so the 9 divisions
	// need two queries; requests rides along in both to tell the two days apart.
	want := map[string]float64{
		"requests":              8,
		"error_rate":            3.0 / 8.0,
		"fallback_rate":         1.0 / 8.0,
		"retry_rate":            2.0 / 8.0,
		"guardrail_rate":        5.0 / 8.0,
		"cache_hit_rate":        7.0 / 8.0,
		"prompt_cache_hit_rate": 300.0 / 900.0,
		"avg_latency":           9877.0 / 8.0,
		"avg_ttft":              3211.0 / 8.0,
		"io_ratio":              900.0 / 400.0,
	}
	for _, metrics := range [][]string{
		{"requests", "error_rate", "fallback_rate", "retry_rate", "guardrail_rate", "io_ratio"},
		{"requests", "cache_hit_rate", "prompt_cache_hit_rate", "avg_latency", "avg_ttft"},
	} {
		res, err := s.Query(context.Background(), QueryParams{
			OrgID:       1,
			Dimensions:  []string{"time"},
			Metrics:     metrics,
			TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 2))},
			Granularity: "day",
		})
		require.NoError(t, err)
		require.Len(t, res.Rows, 2)

		// No sort was requested, so find the two days by their traffic.
		var busy, idle map[string]any
		for _, r := range res.Rows {
			if metricFloat(t, r["requests"]) != 0 {
				busy = r
			} else {
				idle = r
			}
		}
		require.NotNil(t, busy, "the 8-request day")
		require.NotNil(t, idle, "the empty day")

		for _, metric := range metrics {
			assert.InDelta(t, want[metric], metricFloat(t, busy[metric]), 1e-9, "%s", metric)
			assert.Zero(t, metricFloat(t, idle[metric]), "no traffic: %s", metric)
		}
	}
}

// A day-granularity range covers every day it overlaps, whichever table holds
// it. The daily fold only covers days that have ended, so the fold's look-back
// window and today are read from the hourly table; the older days come from
// the daily one. day_bucket is a DATE: PostgreSQL truncates a time.Time bound
// to that date, so the old raw bounds dropped the end day (today, for every
// preset — end is now), and SQLite compared full timestamps and dropped a day
// whose start bound fell mid-day.
func TestQuery_DailyRange_CoversWholeDays(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}, &model.DataLensHourlyMetric{}))
	s := NewPgMetricsStore(db, dialecttest.SQLite())

	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)
	// Ten days back: inside last_30d for as long as the test runs, and older
	// than the fold's look-back window, so the daily table is read for them.
	day := today.AddDate(0, 0, -10)
	name := func(v string) *string { return &v }
	for _, row := range []model.DataLensDailyMetric{
		{OrgID: 1, AggLevel: "by_model", ModelName: name("d1"), DayBucket: day, RequestCount: 1},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("d2"), DayBucket: day.AddDate(0, 0, 1), RequestCount: 1},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("d3"), DayBucket: day.AddDate(0, 0, 2), RequestCount: 1},
		// A daily row for a day the query reads from the hourly table: it must
		// not be counted next to the hourly rows.
		{OrgID: 1, AggLevel: "by_model", ModelName: name("yesterday"), DayBucket: yesterday, RequestCount: 100},
	} {
		require.NoError(t, db.Create(&row).Error)
	}
	for _, row := range []model.DataLensHourlyMetric{
		{OrgID: 1, AggLevel: "by_model", ModelName: name("today"), HourBucket: today.Add(time.Hour), RequestCount: 1},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("today"), HourBucket: today.Add(2 * time.Hour), RequestCount: 1},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("yesterday"), HourBucket: yesterday.Add(10 * time.Hour), RequestCount: 3},
	} {
		require.NoError(t, db.Create(&row).Error)
	}

	type rowTotals struct {
		model    string
		requests float64
	}
	models := func(tr TimeRange) []rowTotals {
		res, err := s.Query(context.Background(), QueryParams{
			OrgID: 1, Dimensions: []string{"model"}, Metrics: []string{"requests"},
			TimeRange: tr, Granularity: "day", SortBy: "model", SortOrder: "asc",
		})
		require.NoError(t, err)
		got := []rowTotals{}
		for _, r := range res.Rows {
			got = append(got, rowTotals{r["model_name"].(string), metricFloat(t, r["requests"])})
		}
		return got
	}
	abs := func(start, end time.Time) TimeRange {
		return TimeRange{Type: "absolute", Start: ptrTime(start), End: ptrTime(end)}
	}

	// Bounds that fall inside a day still cover that day on both ends.
	assert.Equal(t, []rowTotals{{"d1", 1}}, models(abs(day.Add(10*time.Hour), day.Add(15*time.Hour))),
		"a range inside the first day sees that day only")
	// Exact midnights stay exclusive at the end.
	assert.Equal(t, []rowTotals{{"d1", 1}}, models(abs(day, day.AddDate(0, 0, 1))))
	assert.Equal(t, []rowTotals{{"d1", 1}, {"d2", 1}}, models(abs(day, day.AddDate(0, 0, 2))))
	assert.Equal(t, []rowTotals{{"d2", 1}, {"d3", 1}}, models(abs(day.AddDate(0, 0, 1).Add(time.Minute), day.AddDate(0, 0, 3))))

	// Presets end at "now": today must be in them, summed from the hourly table
	// once — not next to a stale daily row — like the days before it that the
	// daily fold has not closed yet.
	assert.Equal(t, []rowTotals{{"today", 2}, {"yesterday", 3}}, models(TimeRange{Type: "preset", Preset: "last_7d"}))
	// last_30d crosses the seam: the older days from the daily table, the
	// newest from the hourly one.
	assert.Equal(t, []rowTotals{{"d1", 1}, {"d2", 1}, {"d3", 1}, {"today", 2}, {"yesterday", 3}},
		models(TimeRange{Type: "preset", Preset: "last_30d"}))
}

// The period-over-period metrics are fractions like every other percent-format
// metric: cost 150 against 100 in the previous period is +0.5, not +50.
func TestQuery_ComparisonMetric_IsAFraction(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialecttest.SQLite())

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	yesterday := day.AddDate(0, 0, -1)
	name := func(v string) *string { return &v }
	for _, r := range []model.DataLensDailyMetric{
		{OrgID: 1, AggLevel: "by_model", ModelName: name("up"), DayBucket: day, TotalCost: 150},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("up"), DayBucket: yesterday, TotalCost: 100},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("down"), DayBucket: day, TotalCost: 80},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("down"), DayBucket: yesterday, TotalCost: 100},
		// No previous period: 0 rather than a division by zero.
		{OrgID: 1, AggLevel: "by_model", ModelName: name("new"), DayBucket: day, TotalCost: 5},
	} {
		require.NoError(t, db.Create(&r).Error)
	}

	res, err := s.Query(context.Background(), QueryParams{
		OrgID: 1, Dimensions: []string{"model"}, Metrics: []string{"cost", "cost_change_pct"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day", SortBy: "model", SortOrder: "asc",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 3)
	byModel := map[string]map[string]any{}
	for _, r := range res.Rows {
		byModel[r["model_name"].(string)] = r
	}
	assert.InDelta(t, 0.5, metricFloat(t, byModel["up"]["cost_change_pct"]), 1e-9)
	assert.InDelta(t, -0.2, metricFloat(t, byModel["down"]["cost_change_pct"]), 1e-9)
	assert.Zero(t, metricFloat(t, byModel["new"]["cost_change_pct"]))
	// The current period itself is unchanged by the comparison.
	assert.InDelta(t, 150.0, metricFloat(t, byModel["up"]["cost"]), 1e-9)
}

// The tool rollup is a daily table too: same whole-day range, and its average
// divides INTEGER sums on SQLite unless the numerator is promoted.
func TestQueryToolMetrics_RangeAndAverage(t *testing.T) {
	s, db := newToolMetricsDB(t)
	seedToolRows(t, db)
	day := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	key7 := int64(7)
	// A day whose average is not a whole number of milliseconds.
	require.NoError(t, db.Create(&model.DataLensToolDailyMetric{
		OrgID: 1, DayBucket: day.AddDate(0, 0, 2), APIKeyID: &key7, ToolName: "mcp/fs/read_file",
		McpCalls: 3, TotalDurationMs: 500, DurationSamples: 3,
	}).Error)

	res, err := s.Query(context.Background(), QueryParams{
		OrgID: 1, Dimensions: []string{"tool"}, Metrics: []string{"tool_first_seen", "mcp_calls", "mcp_avg_duration"},
		// Both bounds fall inside a day: days 20, 21 and 22 are all covered.
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day.Add(10 * time.Hour)), End: ptrTime(day.AddDate(0, 0, 2).Add(10 * time.Hour))},
		Granularity: "day",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 4)
	byDay := map[string]map[string]any{}
	for _, r := range res.Rows {
		byDay[fmt.Sprintf("%v|%v", r["tool_name"], r["time_bucket"])] = r
	}
	assert.EqualValues(t, 1, byDay["exec_shell|2026-10-20"]["tool_first_seen"], "start bound mid-day still covers day 20")
	assert.EqualValues(t, 10, byDay["mcp/fs/read_file|2026-10-20"]["mcp_calls"])
	assert.EqualValues(t, 5, byDay["mcp/fs/read_file|2026-10-21"]["mcp_calls"], "end bound mid-day still covers day 21")
	assert.InDelta(t, 125.0, metricFloat(t, byDay["mcp/fs/read_file|2026-10-20"]["mcp_avg_duration"]), 1e-9)
	assert.InDelta(t, 500.0/3.0, metricFloat(t, byDay["mcp/fs/read_file|2026-10-22"]["mcp_avg_duration"]), 1e-9, "INTEGER division would give 166")
}
