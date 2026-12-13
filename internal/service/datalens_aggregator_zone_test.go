package service

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// openAggInZone opens the scratch database with the given session time zone —
// the statistics timezone, which the server puts into the DSN.
func openAggInZone(t *testing.T, pg *dialecttest.PGDB, zone string) *gorm.DB {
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

// A folded day is whole in whatever session time zone the statistics timezone
// selects. The fold's window is bounded by UTC midnights while its days are
// cut in the session zone; a day cut at a bound kept only the hours on the
// window's side of it, and stayed that way once it had left the window.
// Backfill and the live cycle both run here, on the real schema, with a
// request and a tool call in every hour of six days.
func TestAggregateDaily_KeepsWholeDaysInTheSessionZone(t *testing.T) {
	pg := dialecttest.PG(t)
	db := pg.DB
	org := int64(78)
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	from := today.AddDate(0, 0, -6)

	require.NoError(t, db.Exec("INSERT INTO organizations (id, name, display_name, status, created_at, updated_at) VALUES (?, 'fold-org', 'fold-org', 1, now(), now())", org).Error)
	// usage_logs references its owner rows; the ids come from the rows.
	role := model.Role{Name: "fold-role", DisplayName: "fold"}
	require.NoError(t, db.Create(&role).Error)
	user := model.User{Username: "fold-user", DisplayName: "fold", PasswordHash: "x", RoleID: role.ID, OrgID: &org}
	require.NoError(t, db.Create(&user).Error)
	key := model.APIKey{Name: "fold-key", KeyPrefix: "cl-fold", KeyHash: "fold-key-hash", Status: 1, OrgID: &org}
	require.NoError(t, db.Create(&key).Error)

	var usage []model.UsageLog
	for h := from; h.Before(today); h = h.Add(time.Hour) {
		id := strconv.FormatInt(h.Unix(), 10)
		usage = append(usage, model.UsageLog{
			RequestID: "u" + id, APIKeyID: &key.ID, SessionID: "s" + id,
			RouteType: "primary", ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
			InputTokens: 10, Cost: 0.001, StatusCode: 200, Currency: "CNY", OrgID: &org,
			CreatedAt: h.Add(5 * time.Minute),
		})
		require.NoError(t, db.Exec("INSERT INTO mcp_tool_call_logs (org_id, server_name, tool_name, method, status, api_key_id, created_at) VALUES (?, 'db', 'query', 'tools/call', 1, ?, ?)",
			org, key.ID, h.Add(5*time.Minute)).Error)
	}
	require.NoError(t, db.CreateInBatches(usage, 100).Error)

	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) { runWholeDayFold(t, pg, zone, org, now) })
	}
}

func runWholeDayFold(t *testing.T, pg *dialecttest.PGDB, zone string, org int64, now time.Time) {
	t.Helper()
	db := openAggInZone(t, pg, zone)
	for _, table := range []string{"datalens_hourly_metrics", "datalens_daily_metrics", "datalens_tool_daily_metrics"} {
		require.NoError(t, db.Exec("DELETE FROM "+table+" WHERE org_id = ?", org).Error)
	}

	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	// Backfill starts a whole UTC day early, so its first local day lacks the
	// hours before it; every day from the next one on must be whole.
	backfillDays := 5
	firstWhole := today.AddDate(0, 0, -(backfillDays - 1))
	svc := NewDataLensAggregatorService(db, dialect.NewPostgresDialect(pg.Cfg),
		config.DataLensConfig{Agg: config.DataLensAggConfig{BackfillDays: backfillDays}})
	svc.backfill(context.Background())
	require.NoError(t, svc.AggregateOnce(context.Background()))

	// The expectation in Go's own calendar for the zone, not in SQL: the hours
	// seeded into each local day, and the days that end before the fold's
	// window does.
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	hours := map[string]int{}
	for h := today.AddDate(0, 0, -6); h.Before(today); h = h.Add(time.Hour) {
		hours[h.In(loc).Format("2006-01-02")]++
	}
	var want []string
	for d := firstWhole.In(loc); ; d = d.AddDate(0, 0, 1) {
		start, err := time.ParseInLocation("2006-01-02", d.Format("2006-01-02"), loc)
		require.NoError(t, err)
		if start.AddDate(0, 0, 1).After(today) {
			break
		}
		want = append(want, d.Format("2006-01-02"))
	}
	require.GreaterOrEqual(t, len(want), 3, "%s: whole days up to the last complete one", zone)

	type dayRow struct {
		Day      string
		Requests int64
		Sessions int64
		Keys     int64
	}
	var daily []dayRow
	require.NoError(t, db.Raw("SELECT day_bucket::text AS day, request_count AS requests, distinct_sessions AS sessions, distinct_keys AS keys FROM datalens_daily_metrics WHERE org_id = ? AND agg_level = 'global'", org).Scan(&daily).Error)
	byDay := map[string]dayRow{}
	for _, r := range daily {
		byDay[r.Day] = r
		assert.LessOrEqual(t, r.Requests, int64(hours[r.Day]), "%s: day %s counts no hour twice", zone, r.Day)
	}
	var tools []dayRow
	require.NoError(t, db.Raw("SELECT day_bucket::text AS day, mcp_calls AS requests FROM datalens_tool_daily_metrics WHERE org_id = ?", org).Scan(&tools).Error)
	toolByDay := map[string]int64{}
	for _, r := range tools {
		toolByDay[r.Day] += r.Requests
	}

	for _, day := range want {
		r := byDay[day]
		assert.Equal(t, int64(hours[day]), r.Requests, "%s: day %s holds every hour's requests", zone, day)
		assert.Equal(t, int64(hours[day]), r.Sessions, "%s: day %s counts the sessions of all its hours", zone, day)
		assert.Equal(t, int64(1), r.Keys, "%s: day %s distinct keys", zone, day)
		assert.Equal(t, int64(hours[day]), toolByDay[day], "%s: day %s holds every hour's tool calls", zone, day)
	}
}
