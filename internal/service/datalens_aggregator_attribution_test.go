package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Attribution owners: the by_user / by_project / by_cost_center levels carry
// their own column from the hourly INSERT through the daily roll-up. Requests
// with no owner form a row of their own (NULL, not 0), and the levels that
// predate the columns leave all three NULL.
// A request written before user_id existed is filed under its key's current
// holder — the stand-in the usage list, the user_id filter and
// GET /usage/attribution apply — so the by_user totals agree with them.
func TestAggregatorAttributionLevelsSQLite(t *testing.T) {
	db := newAggSQLite(t)
	org := int64(1)
	key, orphanKey := int64(7), int64(8)
	alice, bob := int64(11), int64(12)
	project, costCenter := int64(21), int64(31)
	y := time.Now().UTC().AddDate(0, 0, -1)
	at := time.Date(y.Year(), y.Month(), y.Day(), 14, 5, 0, 0, time.UTC)

	keyRow := func(id int64, name string, holder *int64) model.APIKey {
		return model.APIKey{ID: id, Name: name, KeyPrefix: "cl-a", KeyHash: "holder-" + name, Status: 1, OrgID: &org, CreatedByID: holder}
	}
	heldKey := keyRow(key, "held-by-alice", &alice)
	orphan := keyRow(orphanKey, "no-holder", nil)
	require.NoError(t, db.Create(&heldKey).Error)
	require.NoError(t, db.Create(&orphan).Error)

	row := func(id string, key int64, user, proj, center *int64, offset time.Duration) model.UsageLog {
		return model.UsageLog{RequestID: id, APIKeyID: &key, RouteType: "primary", ModelRequested: "gpt-x", ModelUsed: "gpt-x",
			InputTokens: 10, Cost: 0.01, StatusCode: 200, Currency: "CNY", OrgID: &org, CreatedAt: at.Add(offset),
			UserID: user, ProjectID: proj, CostCenterID: center}
	}
	usage := []model.UsageLog{
		row("a1", key, &alice, &project, &costCenter, 0),
		row("a2", key, &alice, &project, &costCenter, time.Minute),
		row("a3", key, &bob, &project, nil, 2*time.Minute),
		// Written before the attribution columns existed: the first under a key that has a
		// holder, the second under a key that has none.
		row("a4", key, nil, nil, nil, 3*time.Minute),
		row("a5", orphanKey, nil, nil, nil, 4*time.Minute),
	}
	usage[4].SessionID = "s-orphan"
	for i := range usage {
		require.NoError(t, db.Create(&usage[i]).Error, "usage %d", i)
	}

	svc := NewDataLensAggregatorService(db, dialecttest.SQLite(), config.DataLensConfig{
		Agg: config.DataLensAggConfig{BackfillDays: 1}, // yesterday: backfill covers the completed day
	})
	svc.backfill(context.Background())
	require.NoError(t, svc.AggregateOnce(context.Background()))

	// requests per owner; "" is the row with no owner
	want := map[string]map[string]int64{
		"by_user":        {"11": 3, "12": 1, "": 1},
		"by_project":     {"21": 3, "": 2},
		"by_cost_center": {"31": 2, "": 3},
	}
	levels := map[string]string{"by_user": "user_id", "by_project": "project_id", "by_cost_center": "cost_center_id"}
	for table, bucket := range map[string]string{"datalens_hourly_metrics": "hour_bucket", "datalens_daily_metrics": "day_bucket"} {
		for level, column := range levels {
			var rows []struct {
				ID       *int64
				Requests int64
			}
			require.NoError(t, db.Raw(fmt.Sprintf(
				`SELECT %s AS id, SUM(request_count) AS requests FROM %s WHERE agg_level = ? AND org_id = 1 AND date(%s) = date(?) GROUP BY %s`,
				column, table, bucket, column), level, at).Scan(&rows).Error)
			got := map[string]int64{}
			for _, r := range rows {
				owner := ""
				if r.ID != nil {
					owner = fmt.Sprint(*r.ID)
				}
				got[owner] = r.Requests
			}
			assert.Equal(t, want[level], got, "%s at level %s", table, level)
		}

		// The older levels never write the three columns.
		var leaked int64
		require.NoError(t, db.Raw(`SELECT COUNT(*) FROM `+table+` WHERE agg_level NOT IN ('by_user', 'by_project', 'by_cost_center')
			AND (user_id IS NOT NULL OR project_id IS NOT NULL OR cost_center_id IS NOT NULL)`).Scan(&leaked).Error)
		assert.Zero(t, leaked, "%s: the older levels leave the owner columns NULL", table)
	}

	// The daily distinct counts read the user through the same stand-in: alice's day counts
	// the one key her three requests (one of them pre-upgrade) were made with.
	var aliceKeys int64
	require.NoError(t, db.Raw(`SELECT COALESCE(SUM(distinct_keys), 0) FROM datalens_daily_metrics
		WHERE agg_level = 'by_user' AND org_id = 1 AND user_id = 11 AND date(day_bucket) = date(?)`, at).Scan(&aliceKeys).Error)
	assert.EqualValues(t, 1, aliceKeys, "daily distinct_keys filed under the key holder")

	// The row with no owner gets its distinct counts too. The counts are
	// recomputed from usage_logs and joined back on the owner columns, which
	// are NULL for that row: the join used to drop it and leave both at 0.
	distincts := func(level, column string) (keys, sessions int64) {
		row := db.Raw(`SELECT COALESCE(SUM(distinct_keys), 0), COALESCE(SUM(distinct_sessions), 0) FROM datalens_daily_metrics
			WHERE agg_level = ? AND org_id = 1 AND `+column+` IS NULL AND date(day_bucket) = date(?)`, level, at).Row()
		require.NoError(t, row.Scan(&keys, &sessions))
		return
	}
	// No user: a5 alone — the key without a holder.
	keys, sessions := distincts("by_user", "user_id")
	assert.EqualValues(t, 1, keys, "no-user row: distinct_keys")
	assert.EqualValues(t, 1, sessions, "no-user row: distinct_sessions")
	// No project: a4 and a5, made with two different keys.
	keys, _ = distincts("by_project", "project_id")
	assert.EqualValues(t, 2, keys, "no-project row: distinct_keys")
}
