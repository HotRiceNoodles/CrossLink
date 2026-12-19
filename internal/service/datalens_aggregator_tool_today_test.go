package service

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tool rollup takes today's partial day. A day-granularity usage query
// reads the current day from the hourly table; the tool rollup has no hourly
// table, so a call made today has to be in datalens_tool_daily_metrics the
// same day, or it stays invisible until tomorrow. The partial day is rewritten
// whole on every cycle: a later call lands in the same row, not in a second
// one, and yesterday's row is left as it was. In-memory SQLite, no build tag
// and no external database (newAggSQLite).
func TestAggregateToolDaily_TakesTodaysPartialDay(t *testing.T) {
	db := newAggSQLite(t)
	svc := NewDataLensAggregatorService(db, dialecttest.SQLite(), config.DataLensConfig{})

	now := time.Now().UTC()
	made := now.Add(-time.Minute)
	if made.Format("2006-01-02") != now.Format("2006-01-02") {
		t.Skip("a minute ago is already yesterday (SQLite cuts its days in UTC)")
	}
	org := int64(91)
	key := int64(5)
	call := func(tool string, at time.Time, status int16) {
		t.Helper()
		require.NoError(t, db.Create(&testMCPToolCallLog{
			OrgID: &org, RequestID: "r-" + tool, ServerName: "fs", ToolName: tool, Method: "tools/call",
			Duration: 20, Status: status, APIKeyID: key, CreatedAt: at,
		}).Error)
	}
	call("read_file", now.AddDate(0, 0, -1), 1)
	call("read_file", made, 1)
	require.NoError(t, db.Create(&model.AgentToolsetEvent{OrgID: org, APIKeyID: key, ToolName: "mcp/fs/new_tool", EventType: "first_seen", CreatedAt: made}).Error)

	type row struct {
		Day            string
		ToolName       string
		McpCalls       int64
		McpErrors      int64
		FirstSeenCount int
	}
	read := func() []row {
		var rows []row
		require.NoError(t, db.Raw(`SELECT CAST(day_bucket AS CHAR) AS day, tool_name, mcp_calls, mcp_errors, first_seen_count
			FROM datalens_tool_daily_metrics WHERE org_id = ? ORDER BY day_bucket, tool_name`, org).Scan(&rows).Error)
		return rows
	}
	today, yesterday := made.Format("2006-01-02"), now.AddDate(0, 0, -1).Format("2006-01-02")

	ctx := context.Background()
	require.NoError(t, svc.AggregateOnce(ctx))
	assert.Equal(t, []row{
		{Day: yesterday, ToolName: "mcp/fs/read_file", McpCalls: 1},
		{Day: today, ToolName: "mcp/fs/new_tool", FirstSeenCount: 1},
		{Day: today, ToolName: "mcp/fs/read_file", McpCalls: 1},
	}, read(), "today's call and today's event are in the rollup the same day")

	/* A second call today: the next cycle rewrites the partial day — the same row grows, no second row appears */
	call("read_file", time.Now().UTC(), 0)
	require.NoError(t, svc.AggregateOnce(ctx))
	assert.Equal(t, []row{
		{Day: yesterday, ToolName: "mcp/fs/read_file", McpCalls: 1},
		{Day: today, ToolName: "mcp/fs/new_tool", FirstSeenCount: 1},
		{Day: today, ToolName: "mcp/fs/read_file", McpCalls: 2, McpErrors: 1},
	}, read())
}
