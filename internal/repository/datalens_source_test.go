package repository

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// granularity, sort_by and sort_order are spelled into SQL (date_trunc('<…>'),
// ORDER BY … <…>). Each must be refused unless it is one of the known values.
func TestValidateQueryParams_RefusesWhatIsSpelledIntoSQL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(p *QueryParams)
		want   string
	}{
		{"granularity", func(p *QueryParams) { p.Granularity = "day'); DROP TABLE usage_logs; --" }, "invalid granularity"},
		{"sort_by", func(p *QueryParams) { p.SortBy = "requests; DROP TABLE usage_logs" }, "invalid sort_by"},
		{"sort_order", func(p *QueryParams) { p.SortOrder = "desc; --" }, "invalid sort order"},
		{"sort by a metric that was not requested", func(p *QueryParams) { p.SortBy = "cost" }, "invalid sort_by"},
		{"sort by a dimension that is only filtered on", func(p *QueryParams) {
			p.Filters = []Filter{{Dimension: "team", Operator: "eq", Value: 3}}
			p.SortBy = "team"
		}, "invalid sort_by"},
		{"sort by the time pseudo-dimension", func(p *QueryParams) {
			p.Dimensions = []string{"time", "model"}
			p.SortBy = "time"
		}, "invalid sort_by"},
		{"unknown dimension", func(p *QueryParams) { p.Dimensions = []string{"requests"} }, "unknown dimension"},
		{"unknown metric", func(p *QueryParams) { p.Metrics = []string{"model"} }, "unknown metric"},
		{"unknown filter dimension", func(p *QueryParams) {
			p.Filters = []Filter{{Dimension: "nope", Operator: "eq", Value: 1}}
		}, "unknown filter dimension"},
		{"unknown operator", func(p *QueryParams) {
			p.Filters = []Filter{{Dimension: "team", Operator: "1=1; DROP TABLE usage_logs", Value: 1}}
		}, "invalid filter operator"},
		{"limit", func(p *QueryParams) { p.Limit = MaxQueryLimit + 1 }, "limit too large"},
	} {
		p := QueryParams{Dimensions: []string{"model"}, Metrics: []string{"requests"}}
		tc.mutate(&p)
		err := validateQueryParams(&p)
		require.Error(t, err, tc.name)
		assert.True(t, IsQueryValidationError(err), "%s: the caller's mistake, not a failure", tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
	}

	for _, ok := range []QueryParams{
		{Dimensions: []string{"time", "model"}, Metrics: []string{"requests", "cost"}, Granularity: "week", SortBy: "time_bucket", SortOrder: "desc"},
		{Dimensions: []string{"model"}, Metrics: []string{"requests", "cost"}, SortBy: "cost"},
		{Dimensions: []string{"model"}, Metrics: []string{"requests"}, Granularity: "month", SortBy: "model", SortOrder: "asc"},
		{Dimensions: []string{"route"}, Metrics: []string{"requests"}, Limit: MaxQueryLimit},
		// An export may read up to the row cap it declares.
		{Dimensions: []string{"route"}, Metrics: []string{"requests"}, Limit: 200000, ExportRowCap: 200000},
	} {
		assert.NoError(t, validateQueryParams(&ok), "%+v", ok)
	}

	assert.False(t, IsQueryValidationError(nil))
	assert.False(t, IsQueryValidationError(errors.New("execute query: connection reset")))
	assert.True(t, IsQueryValidationError(fmt.Errorf("query: %w", &QueryValidationError{msg: "unknown metric: x"})), "wrapped")
	assert.True(t, IsQueryTimeout(fmt.Errorf("execute on-the-fly query: %w", &QueryTimeoutError{})))
}

// A filter on an id dimension (team_id, project_id, …) with anything but a
// whole number used to reach PostgreSQL and fail there with SQLSTATE 22P02 —
// a 500 for what is a bad request.
func TestValidateQueryParams_IdFilterNeedsWholeNumbers(t *testing.T) {
	t.Parallel()

	for _, f := range []Filter{
		{Dimension: "project", Operator: "eq", Value: "官网改版"},
		{Dimension: "team", Operator: "eq", Value: nil},
		{Dimension: "team", Operator: "eq", Value: 1.5},
		{Dimension: "user", Operator: "in", Values: []any{float64(4), "x"}},
		{Dimension: "key", Operator: "between", Values: []any{"1", 2.25}},
	} {
		err := validateQueryParams(&QueryParams{Dimensions: []string{"model"}, Metrics: []string{"requests"}, Filters: []Filter{f}})
		require.Error(t, err, "%+v", f)
		assert.True(t, IsQueryValidationError(err), "%+v", f)
		assert.Contains(t, err.Error(), "whole-number", "%+v", f)
		assert.Contains(t, err.Error(), "filter "+f.Dimension, "%+v", f)
	}

	for _, f := range []Filter{
		{Dimension: "project", Operator: "eq", Value: "1"},     // a digit string, as the scope filter spells it
		{Dimension: "project", Operator: "eq", Value: 1},       // an int from Go code
		{Dimension: "team", Operator: "eq", Value: float64(3)}, // a JSON number
		{Dimension: "team", Operator: "in", Values: []any{float64(1), "2"}},
		{Dimension: "team", Operator: "is_null"},                  // takes no value
		{Dimension: "model", Operator: "eq", Value: float64(123)}, // a text column is not checked here
	} {
		assert.NoError(t, validateQueryParams(&QueryParams{Dimensions: []string{"model"}, Metrics: []string{"requests"}, Filters: []Filter{f}}), "%+v", f)
	}
}

// A day-granularity query reads the older days from the daily table and the
// fold's look-back window plus today from the hourly one; hour granularity
// reads the hourly table alone.
func TestPreAggSource_ReadsTheNewestDaysFromTheHourlyTable(t *testing.T) {
	t.Parallel()

	s := NewPgMetricsStore(nil, dialecttest.SQLite())
	params := QueryParams{OrgID: 1, Dimensions: []string{"model"}, Metrics: []string{"requests"}}
	old := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	dayAfter := old.AddDate(0, 0, 1)

	sql, args := s.preAggSource(params, "by_model", "hour", old, dayAfter)
	assert.Equal(t, "SELECT hour_bucket AS bkt, "+sourceColumns(params)+" FROM datalens_hourly_metrics"+
		" WHERE agg_level = ? AND hour_bucket >= ? AND hour_bucket < ? AND org_id = ?", sql)
	assert.Equal(t, []any{"by_model", old, dayAfter, int64(1)}, args)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	tomorrow := today.AddDate(0, 0, 1)
	tail := today.AddDate(0, 0, -DailyFoldLookbackDays)

	// Ended before the window began: the daily table has all of it.
	sql, _ = s.preAggSource(params, "by_model", "day", old, dayAfter)
	assert.True(t, strings.HasPrefix(sql, "SELECT day_bucket AS bkt, "+sourceColumns(params)+" FROM datalens_daily_metrics WHERE"), sql)
	assert.NotContains(t, sql, "hourly")
	assert.NotContains(t, sql, "UNION")

	// Begins inside the window: the daily table has none of it.
	sql, _ = s.preAggSource(params, "by_model", "day", today, tomorrow)
	assert.Contains(t, sql, "FROM datalens_hourly_metrics")
	assert.NotContains(t, sql, "daily")
	assert.NotContains(t, sql, "UNION")

	// Crosses the seam: both, the daily days before the window and the hourly
	// ones from its first day on.
	sql, args = s.preAggSource(params, "by_model", "day", old, tomorrow)
	head, rest, found := strings.Cut(sql, " UNION ALL ")
	require.True(t, found, sql)
	assert.Contains(t, head, "FROM datalens_daily_metrics")
	assert.True(t, strings.HasPrefix(rest, "SELECT "+s.d.DateTrunc("day", "hour_bucket")+" AS bkt,"), rest)
	assert.Equal(t, []any{"by_model", old, tail, int64(1), "by_model", tail.Add(-24 * time.Hour), tomorrow, tail, int64(1)}, args)

	// The seam is the session time zone's day of the boundary: the database
	// truncates the bound itself, on both sides of it.
	assert.Equal(t, 3, strings.Count(sql, s.dayOfBound()), sql)
}

func TestNeededDimensions(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"model", "team", "project"}, neededDimensions(
		[]string{"time", "model", "status"}, []Filter{{Dimension: "team"}, {Dimension: "project"}, {Dimension: "model"}}))
	assert.Nil(t, neededDimensions([]string{"time"}, nil))
}

// QueryDrillDown turns the path into filters. The console sends every step
// again as an eq filter: the condition is kept once, and counted once against
// the filter limit.
func TestQueryDrillDown_PathStepsAreNotDoubled(t *testing.T) {
	t.Parallel()

	qp := drillQueryParams(DrillDownParams{
		TargetDim: "model",
		Path:      []DrillStep{{Dimension: "project", Value: "21"}},
		Filters: []Filter{
			{Dimension: "project", Operator: "eq", Value: "21"}, // the step again
			{Dimension: "project", Operator: "neq", Value: "22"},
			{Dimension: "team", Operator: "eq", Value: "3"},
		},
	})
	want := []Filter{
		{Dimension: "project", Operator: "eq", Value: "21"},
		{Dimension: "project", Operator: "neq", Value: "22"},
		{Dimension: "team", Operator: "eq", Value: "3"},
	}
	assert.Equal(t, want, qp.Filters)
	assert.Equal(t, []string{"model"}, qp.Dimensions)
}
