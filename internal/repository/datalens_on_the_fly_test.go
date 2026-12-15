package repository_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A DataLens query reads a pre-aggregation level only when that level carries
// every dimension it groups or filters by. Anything else is aggregated from
// usage_logs on the fly, with the hourly aggregation's own SELECT — the store
// is wired to the real aggregator here, as internal/app wires it.
//
// Five requests in org 1, all made with key 7:
//
//	r1  team A, alice, 官网改版, primary route, m1
//	r2  team A, bob,   官网改版, primary route, m1
//	r3  team A, alice, other,    fallback route, m2
//	r4  team B, bob,   官网改版, primary route, m1
//	r5  no team, no user, 官网改版, primary route, m1
type onTheFlyFixture struct {
	db    *gorm.DB
	store *repository.PgMetricsStore
	day   time.Time // the day every row is dated
	start time.Time // that day's midnight
}

func newOnTheFlyFixture(t *testing.T) *onTheFlyFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.APIKey{}, &model.Team{}, &model.Project{}, &model.User{},
		&model.DataLensDailyMetric{}, &model.DataLensHourlyMetric{}))

	dia := dialecttest.SQLite()
	store := repository.NewPgMetricsStore(db, dia)
	store.SetOnTheFlySource(service.NewDataLensAggregatorService(db, dia, config.DataLensConfig{}).OnTheFly)

	org := int64(1)
	inTeamA, teamB := int64(3), int64(4)
	alice, bob := int64(11), int64(12)
	relaunch, other := int64(21), int64(22)
	key := int64(7)
	day := time.Date(2026, 11, 20, 14, 5, 0, 0, time.UTC)

	require.NoError(t, db.Create(&model.Team{ID: inTeamA, OrgID: &org, Name: "a", DisplayName: "Team A", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Team{ID: teamB, OrgID: &org, Name: "b", DisplayName: "Team B", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Project{ID: relaunch, OrgID: org, Name: "官网改版"}).Error)
	require.NoError(t, db.Create(&model.Project{ID: other, OrgID: org, Name: "other"}).Error)
	for _, u := range []model.User{{ID: alice, Username: "alice", DisplayName: "Alice"}, {ID: bob, Username: "bob", DisplayName: "Bob"}} {
		require.NoError(t, db.Create(&u).Error)
	}

	row := func(id, mdl, route string, team, user, project *int64, cost, billable float64) model.UsageLog {
		return model.UsageLog{RequestID: id, APIKeyID: &key, TeamID: team, UserID: user, ProjectID: project, RouteType: route,
			ModelRequested: mdl, ModelUsed: mdl, InputTokens: 100, Cost: cost, BillableCost: billable,
			StatusCode: 200, Currency: "CNY", OrgID: &org, CreatedAt: day}
	}
	for _, u := range []model.UsageLog{
		row("r1", "m1", "primary", &inTeamA, &alice, &relaunch, 0.01, 0.03),
		row("r2", "m1", "primary", &inTeamA, &bob, &relaunch, 0.02, 0.05),
		row("r3", "m2", "fallback", &inTeamA, &alice, &other, 0.03, 0.07),
		row("r4", "m1", "primary", &teamB, &bob, &relaunch, 1.00, 9.00),
		row("r5", "m1", "primary", nil, nil, &relaunch, 5, 5),
	} {
		require.NoError(t, db.Create(&u).Error)
	}

	// The team × model level, as the aggregator writes it.
	midnight := day.Truncate(24 * time.Hour)
	str := func(v string) *string { return &v }
	for _, r := range []model.DataLensDailyMetric{
		{OrgID: org, AggLevel: "team_model", TeamID: &inTeamA, ModelName: str("m1"), DayBucket: midnight, RequestCount: 2, InputTokens: 200, TotalCost: 0.03, TotalBillableCost: 0.08},
		{OrgID: org, AggLevel: "team_model", TeamID: &inTeamA, ModelName: str("m2"), DayBucket: midnight, RequestCount: 1, InputTokens: 100, TotalCost: 0.03, TotalBillableCost: 0.07},
		{OrgID: org, AggLevel: "team_model", TeamID: &teamB, ModelName: str("m1"), DayBucket: midnight, RequestCount: 1, InputTokens: 100, TotalCost: 1, TotalBillableCost: 9},
	} {
		require.NoError(t, db.Create(&r).Error)
	}
	return &onTheFlyFixture{db: db, store: store, day: day, start: midnight}
}

func (f *onTheFlyFixture) query(t *testing.T, dims, metrics []string, filters ...repository.Filter) *repository.QueryResult {
	t.Helper()
	end := f.start.AddDate(0, 0, 1)
	res, err := f.store.Query(context.Background(), repository.QueryParams{
		OrgID: 1, Dimensions: dims, Metrics: metrics, Filters: filters,
		TimeRange:   repository.TimeRange{Type: "absolute", Start: &f.start, End: &end},
		Granularity: "day",
	})
	require.NoError(t, err)
	return res
}

func num(t *testing.T, v any) float64 {
	t.Helper()
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case int:
		return float64(n)
	}
	t.Fatalf("not a number: %#v", v)
	return 0
}

// keyed sums "id|id" per row for the given id columns; a missing id (no
// owner) is "-".
func keyed(t *testing.T, rows []map[string]any, metric string, cols ...string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, r := range rows {
		key := ""
		for i, c := range cols {
			if i > 0 {
				key += "|"
			}
			if v, ok := r[c]; ok {
				key += fmt.Sprint(v)
			} else {
				key += "-"
			}
		}
		out[key] += num(t, r[metric])
	}
	return out
}

var inTeamA = repository.Filter{Dimension: "team", Operator: "eq", Value: "3"}

// Model plus a team filter fits the team × model level: still pre-aggregated.
func TestQuery_TeamScopedByModel_ReadsTheTeamModelLevel(t *testing.T) {
	f := newOnTheFlyFixture(t)
	res := f.query(t, []string{"model"}, []string{"requests", "cost"}, inTeamA)

	assert.False(t, res.Meta.OnTheFly, "a level carries these dimensions")
	assert.Equal(t, "datalens_daily_metrics", res.Meta.DataSource)
	assert.Equal(t, map[string]float64{"m1": 2, "m2": 1}, keyed(t, res.Rows, "requests", "model_name"))
	assert.InDelta(t, 0.03, num(t, res.Rows[0]["cost"]), 1e-9)
}

// Model plus any other dimension does not: aggregated from usage_logs, and
// the team filter holds there — team B's and the unassigned requests are not
// in it.
func TestQuery_TeamScopedByProject_AggregatesOnTheFly(t *testing.T) {
	f := newOnTheFlyFixture(t)
	res := f.query(t, []string{"project"}, []string{"requests", "cost", "billable_cost"}, inTeamA)

	assert.True(t, res.Meta.OnTheFly)
	assert.Equal(t, "usage_logs", res.Meta.DataSource)
	assert.Equal(t, map[string]float64{"21": 2, "22": 1}, keyed(t, res.Rows, "requests", "project_id"),
		"r1, r2 under 官网改版 and r3 under other — not r4 (team B) or r5 (no team)")
	assert.Equal(t, map[string]float64{"21": 0.08, "22": 0.07}, keyed(t, res.Rows, "billable_cost", "project_id"))
	names := map[string]string{}
	for _, r := range res.Rows {
		names[fmt.Sprint(r["project_id"])] = fmt.Sprint(r["project"])
	}
	assert.Equal(t, "官网改版", names["21"], "owners are named on the fly like from a level")
}

func TestQueryDrillDown_ProjectToModel_AggregatesOnTheFly(t *testing.T) {
	f := newOnTheFlyFixture(t)
	end := f.start.AddDate(0, 0, 1)
	drill := func(filters ...repository.Filter) *repository.QueryResult {
		res, err := f.store.QueryDrillDown(context.Background(), repository.DrillDownParams{
			OrgID: 1, TargetDim: "model", Metrics: []string{"requests"},
			TimeRange: repository.TimeRange{Type: "absolute", Start: &f.start, End: &end},
			// The console sends the step as a filter too.
			Path:    []repository.DrillStep{{Dimension: "project", Value: "21"}},
			Filters: append([]repository.Filter{{Dimension: "project", Operator: "eq", Value: "21"}}, filters...),
		})
		require.NoError(t, err)
		return res
	}

	res := drill()
	assert.True(t, res.Meta.OnTheFly)
	require.Len(t, res.Rows, 1, "only m1 was requested under 官网改版")
	assert.InDelta(t, 4.0, num(t, res.Rows[0]["requests"]), 1e-9, "r1, r2, r4, r5")

	res = drill(inTeamA)
	require.Len(t, res.Rows, 1)
	assert.InDelta(t, 2.0, num(t, res.Rows[0]["requests"]), 1e-9, "a team member's drill-down stays in their team: r1, r2")
}

// project × user has no level. It used to read the by_user level and answer
// with the project column missing.
func TestQuery_ProjectByUser_AggregatesOnTheFly(t *testing.T) {
	f := newOnTheFlyFixture(t)
	res := f.query(t, []string{"project", "user"}, []string{"requests"})

	assert.True(t, res.Meta.OnTheFly)
	assert.Equal(t, map[string]float64{"21|11": 1, "21|12": 2, "21|-": 1, "22|11": 1},
		keyed(t, res.Rows, "requests", "project_id", "user_id"))
}

// A filter on a column the grouped dimension's level lacks takes the query
// on the fly as well.
func TestQuery_FilterOutsideTheLevel_AggregatesOnTheFly(t *testing.T) {
	f := newOnTheFlyFixture(t)
	res := f.query(t, []string{"user"}, []string{"requests"},
		repository.Filter{Dimension: "project", Operator: "eq", Value: "21"})

	assert.True(t, res.Meta.OnTheFly)
	assert.Equal(t, map[string]float64{"11": 1, "12": 2, "-": 1}, keyed(t, res.Rows, "requests", "user_id"),
		"r3 (alice under the other project) is filtered out, r5 has no user")
}

// The route, error-type and agent dimensions exist only in usage_logs.
func TestQuery_RouteDimension_AggregatesOnTheFly(t *testing.T) {
	f := newOnTheFlyFixture(t)
	res := f.query(t, []string{"route"}, []string{"requests"})

	assert.True(t, res.Meta.OnTheFly)
	assert.Equal(t, map[string]float64{"primary": 4, "fallback": 1}, keyed(t, res.Rows, "requests", "route_type"))
}

func TestQuery_OnTheFly_RefusesWideRangesAndComparisonMetrics(t *testing.T) {
	f := newOnTheFlyFixture(t)
	// project × user has no level: every query here is aggregated on the fly.
	days := func(n int) error {
		start := f.start.AddDate(0, 0, -n)
		_, err := f.store.Query(context.Background(), repository.QueryParams{
			OrgID: 1, Dimensions: []string{"project", "user"}, Metrics: []string{"requests"},
			TimeRange:   repository.TimeRange{Type: "absolute", Start: &start, End: &f.start},
			Granularity: "day",
		})
		return err
	}
	assert.NoError(t, days(90), "last_90d, the widest preset, is allowed")
	err := days(91)
	require.Error(t, err)
	assert.True(t, repository.IsQueryValidationError(err))
	assert.Contains(t, err.Error(), "90 days")

	err = f.try(t, []string{"project", "user"}, []string{"cost_change_pct"})
	require.Error(t, err)
	assert.True(t, repository.IsQueryValidationError(err), "period comparisons need a level")
	assert.NoError(t, f.try(t, []string{"project"}, []string{"cost_change_pct"}), "from a level the comparison is computed")
}

// try runs a one-day query on the fixture's day and returns its error.
func (f *onTheFlyFixture) try(t *testing.T, dims, metrics []string) error {
	t.Helper()
	end := f.start.AddDate(0, 0, 1)
	_, err := f.store.Query(context.Background(), repository.QueryParams{
		OrgID: 1, Dimensions: dims, Metrics: metrics,
		TimeRange:   repository.TimeRange{Type: "absolute", Start: &f.start, End: &end},
		Granularity: "day",
	})
	return err
}

func TestQuery_OnTheFly_SortsAndLimits(t *testing.T) {
	f := newOnTheFlyFixture(t)
	end := f.start.AddDate(0, 0, 1)
	res, err := f.store.Query(context.Background(), repository.QueryParams{
		OrgID: 1, Dimensions: []string{"project", "user"}, Metrics: []string{"requests"},
		TimeRange:   repository.TimeRange{Type: "absolute", Start: &f.start, End: &end},
		Granularity: "day", SortBy: "requests", SortOrder: "desc", Limit: 1,
	})
	require.NoError(t, err)
	assert.True(t, res.Meta.OnTheFly)
	require.Len(t, res.Rows, 1)
	assert.EqualValues(t, 21, res.Rows[0]["project_id"], "the busier row first")
	assert.EqualValues(t, 12, res.Rows[0]["user_id"], "bob's two requests under 官网改版")
	assert.InDelta(t, 2.0, num(t, res.Rows[0]["requests"]), 1e-9)
}

// At day granularity today is in the range: there is no daily row for it yet,
// but the usage rows are there.
func TestQuery_OnTheFly_DayGranularityIncludesToday(t *testing.T) {
	f := newOnTheFlyFixture(t)
	org := int64(1)
	key, relaunch := int64(7), int64(21)
	// In UTC, like the fixture's other rows: SQLite compares the stored text
	// of created_at with the window's bounds as text, and a row written in a
	// zone ahead of UTC fell outside the window between its local midnight
	// and the next UTC one.
	now := time.Now().UTC()
	require.NoError(t, f.db.Create(&model.UsageLog{RequestID: "now", APIKeyID: &key, ProjectID: &relaunch, RouteType: "primary",
		ModelRequested: "m1", ModelUsed: "m1", Cost: 0.01, StatusCode: 200, Currency: "CNY", OrgID: &org, CreatedAt: now}).Error)

	res, err := f.store.Query(context.Background(), repository.QueryParams{
		OrgID: 1, Dimensions: []string{"time", "project", "user"}, Metrics: []string{"requests"},
		TimeRange:   repository.TimeRange{Type: "preset", Preset: "last_7d"},
		Granularity: "day",
	})
	require.NoError(t, err)
	today := now.Format("2006-01-02")
	var todayRequests float64
	for _, r := range res.Rows {
		if fmt.Sprint(r["time_bucket"]) == today {
			todayRequests = num(t, r["requests"])
		}
	}
	assert.InDelta(t, 1.0, todayRequests, 1e-9, "the request made today is in a day-granularity preset")
}

// Every metric is computed from the measures a source exposes. A metric over
// a column the source does not select fails at run time only — and only for
// the query that asks for it.
func TestQuery_EveryMetric_ComputesFromBothSources(t *testing.T) {
	f := newOnTheFlyFixture(t)
	metrics := []string{
		"requests", "cost", "billable_cost", "input_tokens", "output_tokens", "total_tokens",
		"reasoning_tokens", "cache_read_tokens", "cache_creation_tokens", "tiered_requests", "tool_requests", "avg_latency",
		"cost_per_1k", "cost_per_request", "billable_cost_per_1k", "billable_cost_per_request", "error_rate", "fallback_rate",
		"retry_rate", "guardrail_rate", "cache_hit_rate", "prompt_cache_hit_rate", "avg_ttft", "io_ratio",
	}
	for i := 0; i < len(metrics); i += 6 {
		chunk := metrics[i:min(i+6, len(metrics))]
		require.Len(t, f.query(t, []string{"model"}, chunk, inTeamA).Rows, 2, "pre-aggregated: %v", chunk)
		require.Len(t, f.query(t, []string{"route"}, chunk).Rows, 2, "on the fly: %v", chunk)
	}
}
