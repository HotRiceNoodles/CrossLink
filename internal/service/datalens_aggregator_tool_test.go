package service

import (
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildToolDailySQL asserts the shape of the tool rollup INSERT without
// needing a database. Semantic behavior (two sources folded into one insert,
// mcp name prefixing, key-0 → NULL) is covered here; data correctness lives
// in the integration test.
func TestBuildToolDailySQL(t *testing.T) {
	d := dialect.NewPostgresDialect(dialect.DBConfig{})
	svc := NewDataLensAggregatorService(nil, d, config.DataLensConfig{})

	start := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	sql, args := svc.buildToolDailySQL(start, end)

	// Each source's WHERE binds its own positional placeholders: the plain
	// instant bound a day early, then the window's start and end cut to days.
	dayEarly := start.Add(-24 * time.Hour)
	require.Equal(t, []any{dayEarly, start, end, dayEarly, start, end}, args)

	for _, want := range []string{
		"INSERT INTO datalens_tool_daily_metrics",
		"FROM mcp_tool_call_logs l",
		"l.method = 'tools/call'",
		"'mcp/' || l.server_name || '/' || l.tool_name AS tool_name",
		"NULLIF(l.api_key_id, 0) AS api_key_id",
		"UNION ALL",
		"FROM agent_toolset_events e",
		"e.event_type = 'first_seen'",
		"e.event_type = 'definition_changed'",
		"e.event_type = 'disappeared'",
	} {
		assert.Contains(t, sql, want)
	}
	// No PostgreSQL-only constructs: the in-memory SQLite unit tests execute
	// this SQL as-is.
	assert.NotContains(t, sql, "ON CONFLICT")
	assert.NotContains(t, sql, "$1")
	assert.Equal(t, 2, strings.Count(sql, "created_at >= ? AND date_trunc('day', "))
	assert.Equal(t, 2, strings.Count(sql, ") >= date_trunc('day', CAST(? AS TIMESTAMPTZ)) AND date_trunc('day', "))
	assert.Equal(t, 2, strings.Count(sql, ") < date_trunc('day', CAST(? AS TIMESTAMPTZ)) AND "))
}
