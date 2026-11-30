//go:build integration

package service

// The daily replace deleted the window's UTC day range while the insert
// bucketed by date_trunc('day', hour_bucket) in the session zone. Under a
// zone east of UTC the evening hours of the last UTC day bucket into the next
// local day; those rows survived the delete, and every cycle after the first
// failed on idx_ddm_upsert until the local day caught up with the UTC one
// (the "daily from hourly failed" log lines on an Asia/Shanghai deployment).

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAggregatorDailyReplaceAcrossSessionZones(t *testing.T) {
	// One test per zone: the database helper re-enters the repo root with
	// t.Chdir, which a single test may only do once.
	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/Los_Angeles"} {
		zone := zone
		t.Run(zone, func(t *testing.T) { runAggregatorDailyReplace(t, zone) })
	}
}

func runAggregatorDailyReplace(t *testing.T, zone string) {
	t.Helper()
	db, d, cleanup := testDBInZone(t, zone)
	defer cleanup()

	ctx := context.Background()
	cleanupData(t, db, testOrgID)

	// Four hours at the end of the window's last UTC day: east of UTC they
	// are the first hours of the following local day, west of UTC the window's
	// first day reaches into the previous one.
	now := time.Now().UTC()
	dayEnd := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	dayStart := dayEnd.Add(-3 * 24 * time.Hour)
	insertHourlyMetrics(t, db, testOrgID, dayEnd.Add(-4*time.Hour), 4, 1, 0)

	svc := NewDataLensAggregatorService(db, d, config.DataLensConfig{})
	for cycle := 1; cycle <= 3; cycle++ {
		require.NoError(t, svc.aggregateDailyFromHourly(ctx, dayStart, dayEnd),
			"%s: cycle %d must replace the previous cycle's rows, not collide with them", zone, cycle)
	}

	var rows, requests int64
	require.NoError(t, db.Raw("SELECT COUNT(*), COALESCE(SUM(request_count), 0) FROM datalens_daily_metrics WHERE org_id = ? AND agg_level = 'global'", testOrgID).Row().Scan(&rows, &requests))
	assert.Equal(t, int64(1), rows, "%s: one daily row per key, replaced on every cycle", zone)
	assert.Equal(t, int64(1+2+3+4), requests, "%s: the four hourly rows, summed once", zone)
}
