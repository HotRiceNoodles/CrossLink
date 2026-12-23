package service

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/require"
)

// The daily fold re-folds yesterday every cycle and the full look-back
// window once per day. The distinct counts follow the same days: the fold
// writes them as zero, so a day the cycle does not fold must keep the counts
// it has, not lose them.
func TestAggregateDaily_FoldsFinalDaysOncePerDay(t *testing.T) {
	t.Parallel()
	db := newAggSQLite(t)
	// A look-back that reaches the seeded days, so each cycle re-aggregates
	// their hourly rows from the raw logs.
	svc := NewDataLensAggregatorService(db, dialecttest.SQLite(), config.DataLensConfig{
		Agg: config.DataLensAggConfig{Lookback: "96h"},
	})
	ctx := context.Background()

	now := time.Now().UTC()
	org, key := int64(1), int64(7)
	at := func(daysBack int) time.Time { // 14:00 UTC of a day before today
		d := now.AddDate(0, 0, -daysBack)
		return time.Date(d.Year(), d.Month(), d.Day(), 14, 0, 0, 0, time.UTC)
	}
	finalDay, yesterday := at(2), at(1) // both complete, both in the look-back window

	insert := func(id string, when time.Time, session string) {
		require.NoError(t, db.Create(&model.UsageLog{
			RequestID: id, APIKeyID: &key, OrgID: &org, SessionID: session,
			RouteType: "primary", ModelRequested: "m", ModelUsed: "m", StatusCode: 200,
			Currency: "CNY", CreatedAt: when,
		}).Error)
	}
	insert("final-a", finalDay, "s-final")
	insert("final-b", finalDay.Add(time.Minute), "s-final")
	insert("yesterday-a", yesterday, "s-yesterday")

	globalDay := func(day time.Time) (requests, sessions int64) {
		row := db.Raw(`SELECT COALESCE(SUM(request_count),0), COALESCE(SUM(distinct_sessions),0)
			FROM datalens_daily_metrics
			WHERE agg_level='global' AND org_id=? AND date(day_bucket)=date(?)`, org, day).Row()
		require.NoError(t, row.Scan(&requests, &sessions))
		return requests, sessions
	}
	cycle := func() {
		require.NoError(t, svc.aggregateHourly(ctx))
		require.NoError(t, svc.aggregateDaily(ctx))
	}

	// First cycle of the day: the full window.
	cycle()
	requests, sessions := globalDay(finalDay)
	require.EqualValues(t, 2, requests, "final day requests after the full fold")
	require.EqualValues(t, 1, sessions, "final day distinct sessions after the full fold")
	requests, sessions = globalDay(yesterday)
	require.EqualValues(t, 1, requests)
	require.EqualValues(t, 1, sessions)

	// Rows that arrive afterwards. The next cycle folds yesterday only.
	insert("final-late", finalDay.Add(2*time.Minute), "s-final-late")
	insert("yesterday-late", yesterday.Add(time.Minute), "s-yesterday-late")
	cycle()

	requests, sessions = globalDay(finalDay)
	require.EqualValues(t, 2, requests, "a final day is not re-folded by every cycle")
	require.EqualValues(t, 1, sessions, "... and keeps the distinct counts it has")
	requests, sessions = globalDay(yesterday)
	require.EqualValues(t, 2, requests, "yesterday is re-folded every cycle")
	require.EqualValues(t, 2, sessions, "yesterday's distinct counts follow its fold")

	// The day turns: the full window runs again and picks up the late row.
	svc.fullFoldFor = time.Time{}
	cycle()
	requests, sessions = globalDay(finalDay)
	require.EqualValues(t, 3, requests, "the full fold picks up the late row")
	require.EqualValues(t, 2, sessions)
}
