package repository

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The pre-agg tables hold one copy of the same requests per level. A query by
// an attribution owner must read that owner's level and no other — the rows
// of the other levels would count the same requests again — and must name
// the owners it returns.
func TestQuery_AttributionDimensionsReadTheirOwnLevel(t *testing.T) {
	t.Parallel()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}, &model.Role{}, &model.User{}, &model.Project{}, &model.CostCenter{}))
	s := NewPgMetricsStore(db, dialecttest.SQLite())

	alice := model.User{Username: "alice", DisplayName: "Alice Zhang"}
	gone := model.User{Username: "gone", DisplayName: "Gone User"}
	require.NoError(t, db.Create(&alice).Error)
	require.NoError(t, db.Create(&gone).Error)
	require.NoError(t, db.Delete(&gone).Error, "deleted after its usage was written, as happens in production")
	project := model.Project{OrgID: 1, Name: "mobile-app"}
	costCenter := model.CostCenter{OrgID: 1, Name: "marketing"}
	require.NoError(t, db.Create(&project).Error)
	require.NoError(t, db.Create(&costCenter).Error)

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	id := func(v int64) *int64 { return &v }
	name := func(v string) *string { return &v }
	// Thirteen requests, filed three ways, plus the levels that predate the
	// attribution columns.
	rows := []model.DataLensDailyMetric{
		{OrgID: 1, AggLevel: "by_user", UserID: id(alice.ID), DayBucket: day, RequestCount: 5, TotalCost: 5},
		{OrgID: 1, AggLevel: "by_user", UserID: id(gone.ID), DayBucket: day, RequestCount: 7, TotalCost: 7},
		{OrgID: 1, AggLevel: "by_user", DayBucket: day, RequestCount: 1, TotalCost: 1},
		{OrgID: 1, AggLevel: "by_project", ProjectID: id(project.ID), DayBucket: day, RequestCount: 5, TotalCost: 5},
		{OrgID: 1, AggLevel: "by_project", DayBucket: day, RequestCount: 8, TotalCost: 8},
		{OrgID: 1, AggLevel: "by_cost_center", CostCenterID: id(costCenter.ID), DayBucket: day, RequestCount: 9, TotalCost: 9},
		{OrgID: 1, AggLevel: "by_cost_center", DayBucket: day, RequestCount: 4, TotalCost: 4},
		{OrgID: 1, AggLevel: "global", DayBucket: day, RequestCount: 13, TotalCost: 13},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("m"), DayBucket: day, RequestCount: 13, TotalCost: 13},
		{OrgID: 1, AggLevel: "by_team", TeamID: id(3), DayBucket: day, RequestCount: 13, TotalCost: 13},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}

	query := func(dims []string, filters ...Filter) []map[string]any {
		res, err := s.Query(context.Background(), QueryParams{
			OrgID:       1,
			Dimensions:  dims,
			Metrics:     []string{"requests", "cost"},
			Filters:     filters,
			TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
			Granularity: "day",
		})
		require.NoError(t, err)
		return res.Rows
	}
	// requests per owner; a row with no owner is keyed "unassigned"
	byOwner := func(result []map[string]any, col string) map[string]float64 {
		out := map[string]float64{}
		for _, r := range result {
			key := "unassigned"
			if v, ok := r[col]; ok {
				key = fmt.Sprint(v)
			}
			out[key] += metricFloat(t, r["requests"])
		}
		return out
	}

	users := query([]string{"user"})
	assert.Equal(t, map[string]float64{fmt.Sprint(alice.ID): 5, fmt.Sprint(gone.ID): 7, "unassigned": 1}, byOwner(users, "user_id"),
		"only the by_user level: the other levels hold the same thirteen requests again")
	names := map[string]any{}
	for _, r := range users {
		if v, ok := r["user_id"]; ok {
			names[fmt.Sprint(v)] = r["user"]
		}
	}
	assert.Equal(t, "Alice Zhang", names[fmt.Sprint(alice.ID)])
	assert.Nil(t, names[fmt.Sprint(gone.ID)], "a deleted owner stays a number")

	projects := query([]string{"time", "project"})
	assert.Equal(t, map[string]float64{fmt.Sprint(project.ID): 5, "unassigned": 8}, byOwner(projects, "project_id"))
	for _, r := range projects {
		if fmt.Sprint(r["project_id"]) == fmt.Sprint(project.ID) {
			assert.Equal(t, "mobile-app", r["project"])
		}
	}

	centers := query([]string{"cost_center"})
	assert.Equal(t, map[string]float64{fmt.Sprint(costCenter.ID): 9, "unassigned": 4}, byOwner(centers, "cost_center_id"))
	for _, r := range centers {
		if fmt.Sprint(r["cost_center_id"]) == fmt.Sprint(costCenter.ID) {
			assert.Equal(t, "marketing", r["cost_center"])
		}
	}

	// A filter on the owner narrows within its own level.
	one := query([]string{"user"}, Filter{Dimension: "user", Operator: "eq", Value: fmt.Sprint(alice.ID)})
	require.Len(t, one, 1)
	assert.InDelta(t, 5.0, metricFloat(t, one[0]["requests"]), 1e-9)
	assert.Equal(t, "Alice Zhang", one[0]["user"], "the second query inside the cache TTL names the owner too")
}

// Owner names are cached for five minutes. A query whose owners are all in
// the cache — any repeat inside that window — must still name them: a cache
// hit used to return before the rows were rewritten, so from the second
// query on the result held bare IDs.
func TestQuery_RepeatQueryStillNamesOwners(t *testing.T) {
	t.Parallel()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}, &model.User{}))
	s := NewPgMetricsStore(db, dialecttest.SQLite())

	alice := model.User{Username: "alice", DisplayName: "Alice Zhang"}
	gone := model.User{Username: "gone", DisplayName: "Gone User"}
	require.NoError(t, db.Create(&alice).Error)
	require.NoError(t, db.Create(&gone).Error)
	require.NoError(t, db.Delete(&gone).Error)
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, u := range []model.User{alice, gone} {
		id := u.ID
		require.NoError(t, db.Create(&model.DataLensDailyMetric{OrgID: 1, AggLevel: "by_user", UserID: &id, DayBucket: day, RequestCount: 1}).Error)
	}

	names := func() map[string]any {
		res, err := s.Query(context.Background(), QueryParams{
			OrgID:       1,
			Dimensions:  []string{"user"},
			Metrics:     []string{"requests"},
			TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
			Granularity: "day",
		})
		require.NoError(t, err)
		out := map[string]any{}
		for _, r := range res.Rows {
			out[fmt.Sprint(r["user_id"])] = r["user"]
		}
		return out
	}
	for i := 1; i <= 3; i++ {
		got := names()
		assert.Equal(t, "Alice Zhang", got[fmt.Sprint(alice.ID)], "query %d", i)
		assert.Nil(t, got[fmt.Sprint(gone.ID)], "query %d: a deleted owner stays a number", i)
	}
}

// Applications have no level of their own (they nest under projects): as a
// dimension or a filter they are refused up front, not answered from a level
// whose application column does not exist.
func TestQuery_RejectsApplicationDimension(t *testing.T) {
	t.Parallel()

	err := validateQueryParams(&QueryParams{Dimensions: []string{"application"}, Metrics: []string{"requests"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "application")

	err = validateQueryParams(&QueryParams{Dimensions: []string{"project"}, Metrics: []string{"requests"},
		Filters: []Filter{{Dimension: "application", Operator: "eq", Value: "1"}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "application")
}

func TestResolveAggLevel(t *testing.T) {
	t.Parallel()

	// "time" and "status" sit in every level and decide nothing.
	for dims, want := range map[string]string{
		"user": "by_user", "time,project": "by_project", "cost_center,status": "by_cost_center",
		"model,team,time": "team_model",
	} {
		assert.Equal(t, want, resolveAggLevel(strings.Split(dims, ",")), dims)
	}
	// A set no level carries has no level: reading one dimension's level
	// would count the same requests several times over or answer with the
	// other column empty. It is aggregated from usage_logs instead.
	for _, dims := range [][]string{{"project", "model"}, {"project", "user"}, {"route"}} {
		assert.Equal(t, "", resolveAggLevel(dims), strings.Join(dims, ","))
	}
}
