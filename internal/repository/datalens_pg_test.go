package repository_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The SQL the store assembles, run on PostgreSQL with the real schema.

// openInZone opens the scratch database with the given session time zone —
// the statistics timezone, which the server puts into the DSN.
func openInZone(t *testing.T, pg *dialecttest.PGDB, zone string) *gorm.DB {
	t.Helper()
	cfg := pg.Cfg
	cfg.Timezone = zone
	dia := dialect.NewPostgresDialect(cfg)
	db, err := dia.InitDB()
	require.NoError(t, err)
	db.Logger = logger.Default.LogMode(logger.Silent)
	t.Cleanup(func() { _ = dia.Shutdown(db) })
	return db
}

// A day-granularity query reads the daily table up to the fold's look-back
// window and the hourly table from its first day on. Both bucket their days
// in the session time zone, so the seam between them is that zone's day:
// every day of the range appears exactly once, with the hourly rows on and
// after the seam and the daily rows before it — in whatever zone the
// statistics timezone was set.
func TestQuery_DailyHourlySeam_FollowsTheSessionZone(t *testing.T) {
	pg := dialecttest.PG(t)
	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) { runDailyHourlySeam(t, pg, zone) })
	}
}

func runDailyHourlySeam(t *testing.T, pg *dialecttest.PGDB, zone string) {
	t.Helper()
	db := openInZone(t, pg, zone)
	require.NoError(t, db.Exec("DELETE FROM datalens_daily_metrics WHERE org_id = 77").Error)
	require.NoError(t, db.Exec("DELETE FROM datalens_hourly_metrics WHERE org_id = 77").Error)

	org := int64(77)
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	from := today.AddDate(0, 0, -6)
	seam := today.AddDate(0, 0, -repository.DailyFoldLookbackDays) // the first day read hourly

	// One request every hour from six days ago to this one.
	var hourly []model.DataLensHourlyMetric
	for h := from; !h.After(now.Truncate(time.Hour)); h = h.Add(time.Hour) {
		hourly = append(hourly, model.DataLensHourlyMetric{OrgID: org, AggLevel: "global", HourBucket: h, RequestCount: 1})
	}
	require.NoError(t, db.CreateInBatches(hourly, 100).Error)
	// A daily row for every day around the range, standing 100 requests each —
	// on the days the query reads hourly they must not be counted as well.
	// The date is written as a date: a time.Time would be cast to the session
	// zone's day first.
	var dailyDays []string
	for d := today.AddDate(0, 0, -8); !d.After(today.AddDate(0, 0, 1)); d = d.AddDate(0, 0, 1) {
		day := d.Format("2006-01-02")
		require.NoError(t, db.Exec("INSERT INTO datalens_daily_metrics (org_id, agg_level, status_group, day_bucket, request_count) VALUES (?, 'global', 200, ?, 100)", org, day).Error)
		dailyDays = append(dailyDays, day)
	}

	// The expectation in Go's own calendar for the zone, not in SQL.
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	localDay := func(tm time.Time) string { return tm.In(loc).Format("2006-01-02") }
	first, last := localDay(from), localDay(now)
	wantDays := 0
	for d, _ := time.ParseInLocation("2006-01-02", first, loc); !d.After(now); d = d.AddDate(0, 0, 1) {
		wantDays++
	}
	fromDaily := 0
	for _, day := range dailyDays {
		if day >= first && day < localDay(seam) {
			fromDaily++
		}
	}
	fromHourly := 0
	for _, h := range hourly {
		if localDay(h.HourBucket) >= localDay(seam) {
			fromHourly++
		}
	}

	store := repository.NewPgMetricsStore(db, dialect.NewPostgresDialect(pg.Cfg))
	res, err := store.Query(context.Background(), repository.QueryParams{
		OrgID: org, Dimensions: []string{"time"}, Metrics: []string{"requests"},
		TimeRange:   repository.TimeRange{Type: "absolute", Start: &from, End: &now},
		Granularity: "day",
	})
	require.NoError(t, err)

	var got float64
	for _, r := range res.Rows {
		got += num(t, r["requests"])
	}
	assert.Len(t, res.Rows, wantDays, "%s: every day from %s to %s, none missing at the seam", zone, first, last)
	assert.Equal(t, float64(100*fromDaily+fromHourly), got, "%s: daily rows before %s, hourly rows from it on", zone, localDay(seam))

	// A range that ended before the window began reads the daily table alone:
	// its own days, in the session zone's calendar, and no others.
	oldFrom, oldTo := today.AddDate(0, 0, -8), today.AddDate(0, 0, -6)
	res, err = store.Query(context.Background(), repository.QueryParams{
		OrgID: org, Dimensions: []string{"time"}, Metrics: []string{"requests"},
		TimeRange:   repository.TimeRange{Type: "absolute", Start: &oldFrom, End: &oldTo},
		Granularity: "day",
	})
	require.NoError(t, err)
	got = 0
	oldDays := 0
	for _, day := range dailyDays {
		if day >= localDay(oldFrom) && day < localDay(oldTo) {
			oldDays++
		}
	}
	for _, r := range res.Rows {
		got += num(t, r["requests"])
	}
	require.Positive(t, oldDays)
	assert.Equal(t, float64(100*oldDays), got, "%s: only the range's days, from the daily table", zone)
}

// A bucket reaches the client in the statistics time zone. Buckets are cut in
// that zone, but a driver hands a timestamptz back in the process's own zone:
// before scanMaps moved it, a server running in UTC labelled the Shanghai day
// 12-13 as 2026-12-12T16:00, and a console taking the UTC date showed the day
// before. The zone here is never the process's own, so the test fails wherever
// it runs.
func TestQuery_TimeBucket_IsInTheStatisticsZone(t *testing.T) {
	pg := dialecttest.PG(t)
	_, offset := time.Now().Zone()
	zone := "Asia/Shanghai"
	if offset == 8*60*60 {
		zone = "America/Los_Angeles"
	}
	db := openInZone(t, pg, zone)
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	// The server pins the zone DataLens buckets are cut in: the one the
	// session was opened in.
	repository.SetStatsLocation(loc)
	t.Cleanup(func() { repository.SetStatsLocation(nil) })

	org := int64(78)
	require.NoError(t, db.Exec("DELETE FROM datalens_hourly_metrics WHERE org_id = ?", org).Error)
	require.NoError(t, db.Exec("DELETE FROM datalens_daily_metrics WHERE org_id = ?", org).Error)
	// This hour, read from the hourly table: a day query takes today from it.
	hour := time.Now().UTC().Truncate(time.Hour)
	require.NoError(t, db.Create(&model.DataLensHourlyMetric{OrgID: org, AggLevel: "global", HourBucket: hour, RequestCount: 1}).Error)

	until := hour.Add(time.Hour)
	store := repository.NewPgMetricsStore(db, dialect.NewPostgresDialect(pg.Cfg))
	res, err := store.Query(context.Background(), repository.QueryParams{
		OrgID: org, Dimensions: []string{"time"}, Metrics: []string{"requests"},
		TimeRange:   repository.TimeRange{Type: "absolute", Start: &hour, End: &until},
		Granularity: "day",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)

	got, ok := res.Rows[0]["time_bucket"].(time.Time)
	require.True(t, ok, "a time, not text")
	y, m, d := hour.In(loc).Date()
	want := time.Date(y, m, d, 0, 0, 0, 0, loc)
	assert.Same(t, loc, got.Location())
	assert.Equal(t, want.Format(time.RFC3339), got.Format(time.RFC3339))
}

// On-the-fly aggregation on the real usage table: the aggregator's SELECT over
// usage_logs, filtered, bucketed and named by the store.
func TestQuery_OnTheFly_Postgres(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	require.NoError(t, db.Exec("INSERT INTO organizations (id, name, display_name, status, created_at, updated_at) VALUES (77, 'test-org', 'test-org', 1, now(), now())").Error)

	org := int64(77)
	relaunch, other := int64(21), int64(22)
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour)

	// usage_logs references its owner rows; the ids come from the rows.
	role := model.Role{Name: "otf-role", DisplayName: "otf"}
	require.NoError(t, db.Create(&role).Error)
	newUser := func(name string) model.User {
		u := model.User{Username: "otf-" + name, DisplayName: name, PasswordHash: "x", RoleID: role.ID, OrgID: &org}
		require.NoError(t, db.Create(&u).Error)
		return u
	}
	alice, bob := newUser("alice"), newUser("bob")
	newTeam := func(name string) model.Team {
		team := model.Team{Name: "otf-" + name, DisplayName: name, OrgID: &org, CreatedByID: alice.ID}
		require.NoError(t, db.Create(&team).Error)
		return team
	}
	teamA, teamB := newTeam("a"), newTeam("b")
	key := model.APIKey{Name: "otf-key", KeyPrefix: "cl-otf", KeyHash: "otf-key-hash", Status: 1, OrgID: &org}
	require.NoError(t, db.Create(&key).Error)
	require.NoError(t, db.Create(&model.Project{ID: relaunch, OrgID: org, Name: "官网改版"}).Error)
	require.NoError(t, db.Create(&model.Project{ID: other, OrgID: org, Name: "other"}).Error)

	row := func(id, mdl, route string, team, user *int64, project int64) model.UsageLog {
		return model.UsageLog{RequestID: id, APIKeyID: &key.ID, TeamID: team, UserID: user, ProjectID: &project, RouteType: route,
			ModelRequested: mdl, ModelUsed: mdl, InputTokens: 100, Cost: 0.01, StatusCode: 200, Currency: "CNY", OrgID: &org, CreatedAt: at}
	}
	require.NoError(t, db.Create(&[]model.UsageLog{
		row("r1", "m1", "primary", &teamA.ID, &alice.ID, relaunch),
		row("r2", "m1", "primary", &teamA.ID, &bob.ID, relaunch),
		row("r3", "m2", "fallback", &teamA.ID, &alice.ID, other),
		row("r4", "m1", "primary", &teamB.ID, &bob.ID, relaunch),
		row("r5", "m1", "primary", nil, nil, relaunch),
	}).Error)

	store := repository.NewPgMetricsStore(db, pg.Dia)
	store.SetOnTheFlySource(service.NewDataLensAggregatorService(db, pg.Dia, config.DataLensConfig{}).OnTheFly)
	day := at.Truncate(24 * time.Hour)
	end := day.AddDate(0, 0, 1)
	query := func(dims []string, filters ...repository.Filter) *repository.QueryResult {
		res, err := store.Query(context.Background(), repository.QueryParams{
			OrgID: org, Dimensions: dims, Metrics: []string{"requests"}, Filters: filters,
			TimeRange:   repository.TimeRange{Type: "absolute", Start: &day, End: &end},
			Granularity: "day",
		})
		require.NoError(t, err)
		return res
	}
	// "id|id" as keyed spells it, with "-" for a row without an owner.
	k := func(vals ...any) string {
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = fmt.Sprint(v)
		}
		return strings.Join(parts, "|")
	}

	res := query([]string{"project"}, repository.Filter{Dimension: "team", Operator: "eq", Value: fmt.Sprint(teamA.ID)})
	assert.True(t, res.Meta.OnTheFly)
	assert.Equal(t, "usage_logs", res.Meta.DataSource)
	assert.Equal(t, map[string]float64{k(relaunch): 2, k(other): 1}, keyed(t, res.Rows, "requests", "project_id"))
	for _, r := range res.Rows {
		if fmt.Sprint(r["project_id"]) == k(relaunch) {
			assert.Equal(t, "官网改版", r["project"], "names resolve from usage_logs rows like from a level")
		}
	}

	// The user dimension groups by a subquery (the key-holder stand-in).
	assert.Equal(t, map[string]float64{k(relaunch, alice.ID): 1, k(relaunch, bob.ID): 2, k(relaunch, "-"): 1, k(other, alice.ID): 1},
		keyed(t, query([]string{"project", "user"}).Rows, "requests", "project_id", "user_id"))
	assert.Equal(t, map[string]float64{"primary": 4, "fallback": 1},
		keyed(t, query([]string{"route"}).Rows, "requests", "route_type"))

	// The filter DataLens puts on for a caller outside every team: no row has
	// that team, from a level and on the fly alike — and PostgreSQL takes the
	// negative number spelled as text beside the integer column.
	noTeam := repository.Filter{Dimension: "team", Operator: "eq", Value: "-1"}
	assert.Empty(t, query([]string{"model"}, noTeam).Rows, "the team × model level")
	assert.Empty(t, query([]string{"project"}, noTeam).Rows, "aggregated from usage_logs")

	res, err := store.QueryDrillDown(context.Background(), repository.DrillDownParams{
		OrgID: org, TargetDim: "model", Metrics: []string{"requests"},
		TimeRange: repository.TimeRange{Type: "absolute", Start: &day, End: &end},
		Path:      []repository.DrillStep{{Dimension: "project", Value: k(relaunch)}},
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)
	assert.InDelta(t, 4.0, num(t, res.Rows[0]["requests"]), 1e-9, "r1, r2, r4, r5")
}

// A tool query's team filter on PostgreSQL: the scope sends the team id as
// text, which is compared with the keys' bigint team_id.
func TestQueryToolMetrics_TeamFilter_Postgres(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	org := int64(77)
	tool := "tool-team-pg"
	// The owner and the teams reference their organization; other tests share the row.
	require.NoError(t, db.Exec("INSERT INTO organizations (id, name, display_name, status, created_at, updated_at) VALUES (77, 'test-org', 'test-org', 1, now(), now()) ON CONFLICT (id) DO NOTHING").Error)
	role := model.Role{Name: "tt-role", DisplayName: "tt"}
	require.NoError(t, db.Create(&role).Error)
	owner := model.User{Username: "tt-owner", DisplayName: "tt", PasswordHash: "x", RoleID: role.ID, OrgID: &org}
	require.NoError(t, db.Create(&owner).Error)
	newTeam := func(name string) model.Team {
		team := model.Team{Name: "tt-" + name, DisplayName: name, OrgID: &org, CreatedByID: owner.ID}
		require.NoError(t, db.Create(&team).Error)
		return team
	}
	teamA, teamB := newTeam("a"), newTeam("b")
	newKey := func(name string, team *int64) model.APIKey {
		k := model.APIKey{Name: "tt-" + name, KeyPrefix: "cl-tt", KeyHash: "tt-" + name, Status: 1, OrgID: &org, TeamID: team}
		require.NoError(t, db.Create(&k).Error)
		return k
	}
	a1, a2, b1 := newKey("a1", &teamA.ID), newKey("a2", &teamA.ID), newKey("b1", &teamB.ID)
	t.Cleanup(func() {
		_ = db.Exec("DELETE FROM datalens_tool_daily_metrics WHERE org_id = ? AND tool_name = ?", org, tool).Error
		_ = db.Exec("DELETE FROM api_keys WHERE key_prefix = ?", "cl-tt").Error
		_ = db.Exec("DELETE FROM teams WHERE name LIKE 'tt-%'").Error
		_ = db.Exec("DELETE FROM users WHERE username = ?", "tt-owner").Error
		_ = db.Exec("DELETE FROM roles WHERE name = ?", "tt-role").Error
	})
	day := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	next := day.AddDate(0, 0, 1)
	for _, k := range []model.APIKey{a1, a2, b1} {
		keyID := k.ID
		require.NoError(t, db.Create(&model.DataLensToolDailyMetric{OrgID: org, DayBucket: day, APIKeyID: &keyID, ToolName: tool, McpCalls: 3}).Error)
	}

	store := repository.NewPgMetricsStore(db, pg.Dia)
	sum := func(t *testing.T, value any) float64 {
		t.Helper()
		res, err := store.Query(context.Background(), repository.QueryParams{
			OrgID: org, Dimensions: []string{"tool"}, Metrics: []string{"mcp_calls"},
			Filters:     []repository.Filter{{Dimension: "team", Operator: "eq", Value: value}},
			TimeRange:   repository.TimeRange{Type: "absolute", Start: &day, End: &next},
			Granularity: "day",
		})
		require.NoError(t, err)
		var total float64
		for _, r := range res.Rows {
			total += pgNumber(r["mcp_calls"])
		}
		return total
	}

	t.Run("the team's keys, the id spelled as text and as a number", func(t *testing.T) {
		assert.EqualValues(t, 6, sum(t, fmt.Sprintf("%d", teamA.ID)))
		assert.EqualValues(t, 3, sum(t, int64(teamB.ID)))
	})
	t.Run("no team is nothing", func(t *testing.T) {
		assert.EqualValues(t, 0, sum(t, "-1"))
	})
}

// pgNumber reads a summed column the way the driver returns it.
func pgNumber(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case []byte:
		f, _ := strconv.ParseFloat(string(n), 64)
		return f
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}
