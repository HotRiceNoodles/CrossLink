package service

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tool call made today is in the tool rollup the same day, in whichever
// session time zone the statistics timezone selects: the rollup cuts its days
// there, and it has no hourly table to read the current day from. Kiritimati
// (UTC+14) and Los Angeles (UTC-8) are a calendar day apart for most of every
// UTC day, so a window bounded by UTC midnights leaves one of them without
// its current day.
func TestAggregateToolDaily_TodaysCallLandsInTodaysBucket(t *testing.T) {
	pg := dialecttest.PG(t)
	org := int64(79)
	now := time.Now().UTC()
	tables := []string{"datalens_tool_daily_metrics", "mcp_tool_call_logs"}

	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/Los_Angeles", "Pacific/Kiritimati"} {
		t.Run(zone, func(t *testing.T) {
			db := openAggInZone(t, pg, zone)
			for _, table := range tables {
				require.NoError(t, db.Exec("DELETE FROM "+table+" WHERE org_id = ?", org).Error)
			}
			t.Cleanup(func() {
				for _, table := range tables {
					db.Exec("DELETE FROM "+table+" WHERE org_id = ?", org)
				}
			})
			require.NoError(t, db.Exec("INSERT INTO organizations (id, name, display_name, status, created_at, updated_at) VALUES (?, 'tool-today-org', 'tool-today-org', 1, now(), now()) ON CONFLICT DO NOTHING", org).Error)
			require.NoError(t, db.Exec("INSERT INTO mcp_tool_call_logs (org_id, server_name, tool_name, method, status, api_key_id, created_at) VALUES (?, 'fs', 'today', 'tools/call', 1, 0, ?)", org, now).Error)

			svc := NewDataLensAggregatorService(db, dialect.NewPostgresDialect(pg.Cfg), config.DataLensConfig{})
			require.NoError(t, svc.aggregateToolDaily(context.Background()))

			/* The day is the database's own: the rollup cuts days with date_trunc in the session zone */
			var calls int64
			require.NoError(t, db.Raw("SELECT COALESCE(SUM(mcp_calls), 0) FROM datalens_tool_daily_metrics WHERE org_id = ? AND day_bucket = date_trunc('day', ?::timestamptz)", org, now).Scan(&calls).Error)
			assert.Equal(t, int64(1), calls)
		})
	}
}
