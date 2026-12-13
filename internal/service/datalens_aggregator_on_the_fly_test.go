package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// OnTheFly and the hourly aggregation are one SELECT: a query no
// pre-aggregation level covers (service.OnTheFly) must add up to what the
// levels hold for the same usage rows, whichever dimensions it groups by.
func TestOnTheFly_IsTheHourlyAggregation(t *testing.T) {
	db := newAggSQLite(t)
	ts := seedAggData(t, db)
	svc := NewDataLensAggregatorService(db, dialecttest.SQLite(), config.DataLensConfig{
		Agg: config.DataLensAggConfig{BackfillDays: 1},
	})
	svc.backfill(context.Background())
	require.NoError(t, svc.AggregateOnce(context.Background()))

	// The INSERT of a level is the on-the-fly SELECT of its dimensions plus
	// the level column: the measures cannot drift apart between the two.
	for _, level := range DefaultLevels() {
		insert, _, err := svc.buildHourlySQL(level, ts.y14, ts.y15)
		require.NoError(t, err)
		source, err := svc.OnTheFly(levelQueryDims(t, level))
		require.NoError(t, err)
		withoutLevel := strings.Replace(insert, fmt.Sprintf(", '%s' AS agg_level", level.Name), "", 1)
		require.Contains(t, withoutLevel, "\n"+source, "level %s", level.Name)
	}

	// Over the whole seeded window the on-the-fly totals equal the hourly
	// level's for the same dimensions — and, for dimensions no level carries,
	// the usage rows themselves.
	totals := func(query string, args ...any) (requests, errs int64, cost float64) {
		row := db.Raw(query, args...).Row()
		require.NoError(t, row.Scan(&requests, &errs, &cost))
		return
	}
	window := []any{ts.y14.Add(-time.Hour), time.Now().UTC().Add(time.Hour)}
	levelTotals := func(level string) (int64, int64, float64) {
		return totals(`SELECT COALESCE(SUM(request_count), 0), COALESCE(SUM(error_count), 0), COALESCE(SUM(total_cost), 0)
			FROM datalens_hourly_metrics WHERE agg_level = ? AND org_id = 1`, level)
	}
	for _, tc := range []struct {
		dims  []string // DataLens dimensions, as a query names them
		level string   // the level that holds the same dimensions, if any
	}{
		{nil, "global"},
		{[]string{"model"}, "by_model"},
		{[]string{"team"}, "by_team"},
		{[]string{"key"}, "by_key"},
		{[]string{"team", "model"}, "team_model"},
		// No level carries these: the usage rows are the reference.
		{[]string{"route"}, "global"},
		{[]string{"project", "user"}, "global"},
	} {
		source, err := svc.OnTheFly(tc.dims)
		require.NoError(t, err, "%v", tc.dims)
		gotRequests, gotErrs, gotCost := totals(
			fmt.Sprintf(`SELECT COALESCE(SUM(request_count), 0), COALESCE(SUM(error_count), 0), COALESCE(SUM(total_cost), 0) FROM (%s) src`, source),
			window...)
		wantRequests, wantErrs, wantCost := levelTotals(tc.level)
		// The seeded rows share one team, key and model and all take the
		// primary route, so every grouping adds up to the global totals.
		assert.Equal(t, int64(6), wantRequests, "%v: six org-1 rows seeded", tc.dims)
		assert.Equal(t, wantRequests, gotRequests, "%v: requests", tc.dims)
		assert.Equal(t, wantErrs, gotErrs, "%v: errors", tc.dims)
		assert.InDelta(t, wantCost, gotCost, 1e-9, "%v: cost", tc.dims)
	}

	// A dimension with no usage_logs column is refused, not spelled into SQL.
	_, err := svc.OnTheFly([]string{"application"})
	require.Error(t, err)
}

// levelQueryDims spells a level's dimensions the way a query names them
// (queryDimColumns is keyed by those names).
func levelQueryDims(t *testing.T, level AggregateLevel) []string {
	t.Helper()
	dims := make([]string, 0, len(level.Dimensions))
	for _, col := range level.Dimensions {
		var name string
		for queryName, queryCol := range queryDimColumns {
			if queryCol == col {
				name = queryName
			}
		}
		require.NotEmpty(t, name, "level %s: column %q", level.Name, col)
		dims = append(dims, name)
	}
	return dims
}
