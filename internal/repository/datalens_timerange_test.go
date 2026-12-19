package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetTimeRange on PostgreSQL with no aggregated rows for the org — a fresh
// deployment before the first aggregation run, and any organization without
// traffic yet. MIN and MAX over an empty table are NULL; scanned into
// time.Time they failed the query and the console's time-range endpoint
// answered 500 (seen against a real deployment on 2026-12-17). No rows is the
// zero range, and rows are still read back as before.
func TestGetTimeRange_NoRowsIsTheZeroRange(t *testing.T) {
	pg := dialecttest.PG(t) // not parallel: dialecttest.PG moves the process cwd
	dia := dialect.NewPostgresDialect(pg.Cfg)
	db, err := dia.InitDB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = dia.Shutdown(db) })
	store := repository.NewPgMetricsStore(db, dia)

	const org = 9999
	require.NoError(t, db.Exec("DELETE FROM datalens_hourly_metrics WHERE org_id = ?", org).Error)

	start, end, err := store.GetTimeRange(context.Background(), org)
	require.NoError(t, err)
	assert.True(t, start.IsZero() && end.IsZero(), "no rows: the zero range, not an error")

	first := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	last := first.Add(5 * time.Hour)
	for _, hour := range []time.Time{first, first.Add(2 * time.Hour), last} {
		require.NoError(t, db.Create(&model.DataLensHourlyMetric{OrgID: org, AggLevel: "global", HourBucket: hour, RequestCount: 1}).Error)
	}
	start, end, err = store.GetTimeRange(context.Background(), org)
	require.NoError(t, err)
	assert.True(t, start.Equal(first), "earliest bucket: %s", start)
	assert.True(t, end.Equal(last), "latest bucket: %s", end)
}
