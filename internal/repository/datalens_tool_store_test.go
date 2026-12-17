package repository

import (
	"context"
	"testing"
	"time"

	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newToolMetricsDB(t *testing.T) (*PgMetricsStore, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensToolDailyMetric{}, &model.APIKey{}))
	return NewPgMetricsStore(db, dialecttest.SQLite()), db
}

func seedToolRows(t *testing.T, db *gorm.DB) {
	t.Helper()
	day := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	key7 := int64(7)
	key8 := int64(8)
	rows := []model.DataLensToolDailyMetric{
		// exec_shell: LLM-side tool, events only (no mcp_* counters).
		{OrgID: 1, DayBucket: day, APIKeyID: &key7, ToolName: "exec_shell", FirstSeenCount: 1, DefinitionChangedCount: 2, DisappearedCount: 1},
		// mcp tool, same key/day: calls + errors + duration.
		{OrgID: 1, DayBucket: day, APIKeyID: &key7, ToolName: "mcp/fs/read_file", McpCalls: 10, McpErrors: 2, McpBlocked: 1, TotalDurationMs: 1000, DurationSamples: 8},
		// Same tool next day — must not merge into the day-20 row.
		{OrgID: 1, DayBucket: day.AddDate(0, 0, 1), APIKeyID: &key7, ToolName: "mcp/fs/read_file", McpCalls: 5, TotalDurationMs: 400, DurationSamples: 5},
		// Other key, other org (row must be invisible to org 1 queries).
		{OrgID: 2, DayBucket: day, APIKeyID: &key8, ToolName: "exec_shell", McpCalls: 99, FirstSeenCount: 9},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}
	require.NoError(t, db.Create(&model.APIKey{ID: 7, Name: "smoke-key", KeyHash: "h7", KeyPrefix: "cl-x", Status: 1}).Error)
}

func toolTimeRange() TimeRange {
	// Single-day window (day 20) so one row per group — read_file also has a
	// day-21 row that must stay out of these assertions.
	return TimeRange{Type: "absolute",
		Start: ptrTime(time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)),
		End:   ptrTime(time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC))}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestQueryToolMetrics_GroupingAndAggregates(t *testing.T) {
	s, db := newToolMetricsDB(t)
	seedToolRows(t, db)

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"tool"},
		Metrics:     []string{"mcp_calls", "mcp_avg_duration", "tool_first_seen", "tool_changed", "tool_disappeared"},
		TimeRange:   toolTimeRange(),
		Granularity: "day",
		SortBy:      "mcp_calls",
		SortOrder:   "desc",
	})
	require.NoError(t, err)
	assert.Equal(t, "datalens_tool_daily_metrics", res.Meta.DataSource)

	byTool := map[string]map[string]any{}
	for _, r := range res.Rows {
		byTool[r["tool_name"].(string)] = r
	}
	// exec_shell spans two days (day 20 + day 21 rows exist only on day 20 for
	// exec_shell; read_file spans both days).
	require.Contains(t, byTool, "exec_shell")
	require.Contains(t, byTool, "mcp/fs/read_file")

	// Day 20 row: read_file calls=10, avg duration = 1000/8 = 125ms.
	rf := byTool["mcp/fs/read_file"]
	assert.EqualValues(t, 10, rf["mcp_calls"])
	assert.EqualValues(t, 125, rf["mcp_avg_duration"])
	// exec_shell: events only — first_seen=1, changed=2, no mcp counters.
	es := byTool["exec_shell"]
	assert.EqualValues(t, 1, es["tool_first_seen"])
	assert.EqualValues(t, 2, es["tool_changed"])
	assert.EqualValues(t, 1, es["tool_disappeared"])
	assert.EqualValues(t, 0, es["mcp_calls"])
}

func TestQueryToolMetrics_KeyDimensionResolvesNames(t *testing.T) {
	s, db := newToolMetricsDB(t)
	seedToolRows(t, db)

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"key"},
		Metrics:     []string{"tool_first_seen"},
		TimeRange:   toolTimeRange(),
		Granularity: "day",
	})
	require.NoError(t, err)
	// Org 1 has key 7 only (key 8 belongs to org 2); name resolved from api_keys.
	require.Len(t, res.Rows, 1)
	assert.Equal(t, "smoke-key", res.Rows[0]["key"])
	assert.EqualValues(t, 1, res.Rows[0]["tool_first_seen"])
}

func TestQueryToolMetrics_ToolFilter(t *testing.T) {
	s, db := newToolMetricsDB(t)
	seedToolRows(t, db)

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"tool"},
		Metrics:     []string{"mcp_calls"},
		Filters:     []Filter{{Dimension: "tool", Operator: "eq", Value: "mcp/fs/read_file"}},
		TimeRange:   toolTimeRange(),
		Granularity: "day",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1) // single-day window
	for _, r := range res.Rows {
		assert.Equal(t, "mcp/fs/read_file", r["tool_name"])
		assert.EqualValues(t, 10, r["mcp_calls"])
	}
}

func TestQueryToolMetrics_RejectsMixing(t *testing.T) {
	s, db := newToolMetricsDB(t)
	seedToolRows(t, db)
	ctx := context.Background()

	// Usage metric with tool dimension.
	_, err := s.Query(ctx, QueryParams{
		OrgID: 1, Dimensions: []string{"tool"}, Metrics: []string{"requests"},
		TimeRange: toolTimeRange(), Granularity: "day",
	})
	require.ErrorContains(t, err, "not available for the tool dimension")

	// Tool dimension combined with usage-table dimension.
	_, err = s.Query(ctx, QueryParams{
		OrgID: 1, Dimensions: []string{"tool", "model"}, Metrics: []string{"mcp_calls"},
		TimeRange: toolTimeRange(), Granularity: "day",
	})
	require.ErrorContains(t, err, "cannot be combined with tool metrics")

	// Hourly granularity on a daily rollup.
	_, err = s.Query(ctx, QueryParams{
		OrgID: 1, Dimensions: []string{"tool"}, Metrics: []string{"mcp_calls"},
		TimeRange: toolTimeRange(), Granularity: "hour",
	})
	require.ErrorContains(t, err, "daily-granularity only")

	// Tool metric without tool dimension still routes to the tool table —
	// dimensions default to time only, which is legal.
	res, err := s.Query(ctx, QueryParams{
		OrgID: 1, Dimensions: []string{}, Metrics: []string{"mcp_calls"},
		TimeRange: toolTimeRange(), Granularity: "day",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, res.Rows)
}

// The scope of a team member adds "team = their team" to every DataLens
// query. The tool rollup has no team column, so a tool query by a team member
// used to answer 400. The filter is read through the team's keys instead.
func TestQueryToolMetrics_TeamFilterReadsThroughTheKeys(t *testing.T) {
	s, db := newToolMetricsDB(t)
	day := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	org, teamA, teamB := int64(1), int64(3), int64(4)
	keys := []*model.APIKey{
		{ID: 71, Name: "a1", KeyHash: "h71", KeyPrefix: "cl-x", Status: 1, OrgID: &org, TeamID: &teamA},
		{ID: 72, Name: "a2", KeyHash: "h72", KeyPrefix: "cl-x", Status: 1, OrgID: &org, TeamID: &teamA},
		{ID: 81, Name: "b1", KeyHash: "h81", KeyPrefix: "cl-x", Status: 1, OrgID: &org, TeamID: &teamB},
		{ID: 90, Name: "no-team", KeyHash: "h90", KeyPrefix: "cl-x", Status: 1, OrgID: &org},
	}
	calls := []int64{10, 20, 7, 40}
	for _, k := range keys {
		require.NoError(t, db.Create(k).Error)
	}
	for i, k := range keys {
		require.NoError(t, db.Create(&model.DataLensToolDailyMetric{OrgID: org, DayBucket: day, APIKeyID: &k.ID, ToolName: "t", McpCalls: calls[i]}).Error)
	}
	// A call made with no key at all belongs to no team either.
	require.NoError(t, db.Create(&model.DataLensToolDailyMetric{OrgID: org, DayBucket: day, ToolName: "t", McpCalls: 50}).Error)

	ctx := context.Background()
	toolQuery := func(filters []Filter, dimensions ...string) (*QueryResult, error) {
		if len(dimensions) == 0 {
			dimensions = []string{"tool"}
		}
		return s.Query(ctx, QueryParams{
			OrgID: org, Dimensions: dimensions, Metrics: []string{"mcp_calls"},
			Filters: filters, TimeRange: toolTimeRange(), Granularity: "day",
		})
	}
	sum := func(t *testing.T, filters ...Filter) float64 {
		t.Helper()
		res, err := toolQuery(filters)
		require.NoError(t, err)
		var total float64
		for _, r := range res.Rows {
			total += toFloat64(r["mcp_calls"])
		}
		return total
	}
	teamEQ := func(v any) Filter { return Filter{Dimension: "team", Operator: "eq", Value: v} }

	t.Run("the team's keys, however the id is spelled", func(t *testing.T) {
		assert.EqualValues(t, 30, sum(t, teamEQ("3")), "both keys of team A, spelled as the scope spells it")
		assert.EqualValues(t, 7, sum(t, teamEQ(4)), "spelled as a number")
		assert.EqualValues(t, 20, sum(t, teamEQ("3"), Filter{Dimension: "key", Operator: "eq", Value: "72"}), "with a key filter on top")
	})

	t.Run("no team is nothing", func(t *testing.T) {
		assert.EqualValues(t, 0, sum(t, teamEQ("-1")), "the scope's no-team value")
	})

	t.Run("lists and negations", func(t *testing.T) {
		assert.EqualValues(t, 37, sum(t, Filter{Dimension: "team", Operator: "in", Values: []any{"3", "4"}}))
		assert.EqualValues(t, 127, sum(t, Filter{Dimension: "team", Operator: "in"}), "no values: an empty IN narrows nothing")
		// Team B's key and the key of no team; the keyless row is left out
		// either way.
		assert.EqualValues(t, 47, sum(t, Filter{Dimension: "team", Operator: "neq", Value: "3"}))
		assert.EqualValues(t, 47, sum(t, Filter{Dimension: "team", Operator: "not_in", Values: []any{"3"}}))
	})

	t.Run("what the rollup cannot answer", func(t *testing.T) {
		_, err := toolQuery([]Filter{{Dimension: "team", Operator: "gt", Value: "3"}})
		require.ErrorContains(t, err, "operator gt is not available for the team filter with tool metrics")

		// Grouping by team still needs a team column the rollup does not have.
		_, err = toolQuery(nil, "tool", "team")
		require.ErrorContains(t, err, "cannot be combined with tool metrics")
	})
}
