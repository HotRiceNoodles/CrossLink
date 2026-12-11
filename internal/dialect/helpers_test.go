package dialect

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// KingbaseES delegates every SQL-shaping helper to the PostgreSQL dialect, so
// each test holds both to the same expectation.

func TestDateTrunc(t *testing.T) {
	pg := &PostgresDialect{}
	kingbase := &KingbaseDialect{pg: pg}

	tests := []struct {
		name        string
		granularity string
		column      string
		want        string
	}{
		{
			name:        "day granularity",
			granularity: "day",
			column:      "created_at",
			want:        "date_trunc('day', created_at)",
		},
		{
			name:        "hour granularity",
			granularity: "hour",
			column:      "created_at",
			want:        "date_trunc('hour', created_at)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pg.DateTrunc(tt.granularity, tt.column), "PostgresDialect.DateTrunc()")
			assert.Equal(t, tt.want, kingbase.DateTrunc(tt.granularity, tt.column), "KingbaseDialect.DateTrunc()")
		})
	}
}

func TestDateFormat(t *testing.T) {
	pg := &PostgresDialect{}
	kingbase := &KingbaseDialect{pg: pg}

	tests := []struct {
		name   string
		column string
		format string
		want   string
	}{
		{
			name:   "year-month format",
			column: "created_at",
			format: "%Y-%m",
			want:   "TO_CHAR(created_at, 'YYYY-MM')",
		},
		{
			name:   "full date format",
			column: "ts",
			format: "%Y-%m-%d",
			want:   "TO_CHAR(ts, 'YYYY-MM-DD')",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pg.DateFormat(tt.column, tt.format), "PostgresDialect.DateFormat()")
			assert.Equal(t, tt.want, kingbase.DateFormat(tt.column, tt.format), "KingbaseDialect.DateFormat()")
		})
	}
}

func TestILike(t *testing.T) {
	pg := &PostgresDialect{}
	kingbase := &KingbaseDialect{pg: pg}

	assert.Equal(t, "name ILIKE ?", pg.ILike("name", "?"), "PostgresDialect.ILike()")
	assert.Equal(t, "name ILIKE ?", kingbase.ILike("name", "?"), "KingbaseDialect.ILike()")
}

func TestJSONMergePatch(t *testing.T) {
	pg := &PostgresDialect{}
	kingbase := &KingbaseDialect{pg: pg}

	want := `COALESCE(extra_config::jsonb, '{}') || '{"key":"val"}'::jsonb`
	assert.Equal(t, want, pg.JSONMergePatch("extra_config", `'{"key":"val"}'`), "PostgresDialect.JSONMergePatch()")
	assert.Equal(t, want, kingbase.JSONMergePatch("extra_config", `'{"key":"val"}'`), "KingbaseDialect.JSONMergePatch()")
}

// TestDialectInterface ensures both dialects satisfy the Dialect interface with
// the helper methods.
func TestDialectInterface(t *testing.T) {
	var _ Dialect = &PostgresDialect{}
	var _ Dialect = &KingbaseDialect{pg: &PostgresDialect{}}
}

func TestConditionalCount(t *testing.T) {
	pg := &PostgresDialect{}
	kingbase := &KingbaseDialect{pg: pg}

	tests := []struct {
		name   string
		column string
		value  string
		want   string
	}{
		{
			name:   "status column",
			column: "status",
			value:  "'success'",
			want:   "COUNT(*) FILTER (WHERE status = 'success')",
		},
		{
			name:   "blocked_by column",
			column: "blocked_by",
			value:  "'guardrail'",
			want:   "COUNT(*) FILTER (WHERE blocked_by = 'guardrail')",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pg.ConditionalCount(tt.column, tt.value), "PostgresDialect.ConditionalCount()")
			assert.Equal(t, tt.want, kingbase.ConditionalCount(tt.column, tt.value), "KingbaseDialect.ConditionalCount()")
		})
	}
}

func TestCastFloat(t *testing.T) {
	pg := &PostgresDialect{}
	kingbase := &KingbaseDialect{pg: pg}

	tests := []struct {
		name string
		expr string
		want string
	}{
		{
			name: "simple expression",
			expr: "SUM(duration)",
			want: "SUM(duration)::float",
		},
		{
			name: "division expression",
			expr: "total_count / 100.0",
			want: "total_count / 100.0::float",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pg.CastFloat(tt.expr), "PostgresDialect.CastFloat()")
			assert.Equal(t, tt.want, kingbase.CastFloat(tt.expr), "KingbaseDialect.CastFloat()")
		})
	}
}
