package repository

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/settings"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// Query parameter types
// ---------------------------------------------------------------------------

// Filter represents a dimension filter condition.
type Filter struct {
	Dimension string `json:"dimension"`
	Operator  string `json:"operator"`
	Value     any    `json:"value"`
	Values    []any  `json:"values,omitempty"`
}

// TimeRange specifies the query time window.
type TimeRange struct {
	Type   string     `json:"type"`             // "preset", "relative", "absolute"
	Preset string     `json:"preset,omitempty"` // "last_7d", "last_30d", "last_90d", "this_month", "last_month"
	Start  *time.Time `json:"start,omitempty"`
	End    *time.Time `json:"end,omitempty"`
}

// QueryParams holds all parameters for a DataLens query.
type QueryParams struct {
	OrgID       int64     `json:"org_id"`
	Dimensions  []string  `json:"dimensions"`
	Metrics     []string  `json:"metrics"`
	Filters     []Filter  `json:"filters"`
	TimeRange   TimeRange `json:"time_range"`
	Granularity string    `json:"granularity"` // "hour", "day", "week", "month"
	SortBy      string    `json:"sort_by"`
	SortOrder   string    `json:"sort_order"` // "asc", "desc"
	Limit       int       `json:"limit"`
	// ExportRowCap is the row limit an export may read in place of
	// MaxQueryLimit. Only the export handlers set it: the JSON tag keeps a
	// request body from raising its own limit.
	ExportRowCap int `json:"-"`
	// Accept camelCase variants from frontend — handler maps these after binding.
	FrontendTimeRange *TimeRange `json:"timeRange"`
	FrontendSortBy    string     `json:"sortBy"`
	FrontendSortOrder string     `json:"sortOrder"`
}

// ---------------------------------------------------------------------------
// Result types
// ---------------------------------------------------------------------------

// ColumnMeta describes a single column in the query result.
type ColumnMeta struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Type   string `json:"type"`             // "dimension", "time", "metric"
	Format string `json:"format,omitempty"` // "number", "currency", "ms", "percent"
}

// QueryResult is the unified response for DataLens queries.
type QueryResult struct {
	Columns []ColumnMeta     `json:"columns"`
	Rows    []map[string]any `json:"rows"`
	Total   int              `json:"total"`
	Meta    QueryMeta        `json:"meta"`
}

// QueryMeta carries metadata about the executed query.
type QueryMeta struct {
	QueryTimeMs      int    `json:"query_time_ms"`
	DataSource       string `json:"data_source"`
	Currency         string `json:"currency"`
	LastAggregatedAt string `json:"last_aggregated_at,omitempty"`
	StaleWarning     bool   `json:"stale_warning"`
	// OnTheFly is set when the rows were aggregated from usage_logs for this
	// query instead of read from a pre-aggregation level (DataSource is then
	// "usage_logs").
	OnTheFly bool `json:"on_the_fly,omitempty"`
}

// ---------------------------------------------------------------------------
// Drill-down types
// ---------------------------------------------------------------------------

// DrillDownParams holds parameters for a multi-dimensional drill-down query.
type DrillDownParams struct {
	OrgID      int64       `json:"org_id"`
	Path       []DrillStep `json:"path"`
	CurrentDim string      `json:"current_dim"`
	TargetDim  string      `json:"target_dim"`
	Filters    []Filter    `json:"filters"`
	Metrics    []string    `json:"metrics"`
	TimeRange  TimeRange   `json:"time_range"`
}

// DrillStep represents a single step in the drill-down breadcrumb path.
type DrillStep struct {
	Dimension string `json:"dimension"`
	Value     string `json:"value"`
}

// ---------------------------------------------------------------------------
// Aggregation status types
// ---------------------------------------------------------------------------

// AggregationStatus contains the health status of all aggregation levels.
type AggregationStatus struct {
	Levels []AggLevelStatus `json:"levels"`
}

// AggLevelStatus describes the health of a single aggregation level.
type AggLevelStatus struct {
	Level          string     `json:"level"`
	Type           string     `json:"type"`
	LastSuccessAt  *time.Time `json:"last_success_at"`
	LastDurationMs int        `json:"last_duration_ms"`
	RowsAffected   int        `json:"rows_affected"`
	ErrorMessage   *string    `json:"error_message,omitempty"`
}

// ---------------------------------------------------------------------------
// MetricsStore interface
// ---------------------------------------------------------------------------

// MetricsStore defines the BI data storage abstraction.
// Default implementation uses PostgreSQL pre-aggregation tables;
// future implementations may target ClickHouse or other column stores.
type MetricsStore interface {
	// Query executes a pre-aggregation query.
	Query(ctx context.Context, params QueryParams) (*QueryResult, error)

	// QueryDrillDown translates a drill-down path into filters and delegates to Query.
	QueryDrillDown(ctx context.Context, params DrillDownParams) (*QueryResult, error)

	// GetTimeRange returns the earliest and latest data timestamps for an org;
	// both are zero while it has no aggregated rows.
	GetTimeRange(ctx context.Context, orgID int64) (start, end time.Time, err error)

	// GetAggStatus returns aggregation health for all levels.
	GetAggStatus(ctx context.Context) (*AggregationStatus, error)
}

// ---------------------------------------------------------------------------
// Dimension whitelist — maps safe dimension names to actual column names.
// This prevents SQL injection: only whitelisted dimensions are allowed in
// GROUP BY, WHERE, and ORDER BY clauses.
// ---------------------------------------------------------------------------

// queryableDimensions lists the dimensions a query may group or filter by.
// Each one has an entry in dimensionColumnMap (the column it is read back
// as) and a usage_logs column behind it (service.queryDimColumns). Most have
// a pre-aggregation level of their own (service.DefaultLevels, mirrored by
// levelDimensions); the rest are onTheFlyOnlyDimensions and are always
// answered from usage_logs.
var queryableDimensions = map[string]bool{
	"model":       true,
	"team":        true,
	"key":         true,
	"provider":    true,
	"status":      true,
	"tool":        true, // M3b: routes to datalens_tool_daily_metrics
	"user":        true,
	"project":     true,
	"cost_center": true,
	"route":       true,
	"error_type":  true,
	"agent":       true,
}

var dimensionColumnMap = map[string]string{
	"model":       "model_name",
	"team":        "team_id",
	"key":         "api_key_id",
	"provider":    "provider_id",
	"route":       "route_type",
	"status":      "status_group",
	"error_type":  "error_type",
	"agent":       "agent_type",
	"tool":        "tool_name",
	"user":        "user_id",
	"project":     "project_id",
	"cost_center": "cost_center_id",
}

// DimensionColumn is the column a query dimension is read back as
// (dimensionColumnMap for callers outside the repository). The service
// package checks it against the column each dimension is stored under
// (service.TestQueryDimensions_AgreeWithRepository).
func DimensionColumn(dim string) (string, bool) {
	col, ok := dimensionColumnMap[dim]
	return col, ok
}

// allowedOperators is the set of valid filter operators.
var allowedOperators = map[string]bool{
	"eq": true, "neq": true, "gt": true, "gte": true,
	"lt": true, "lte": true, "in": true, "not_in": true,
	"between": true, "is_null": true, "is_not_null": true,
}

// metricExprs maps metric IDs to their SQL expressions.
// Cost metrics use conditional aggregation on the primary currency;
// non-cost metrics aggregate all currency rows.
type metricDef struct {
	Expr             string        // SQL expression template — may contain {currency} placeholder
	IsCost           bool          // true if this metric needs currency filtering
	Label            string        // human-readable label
	Format           string        // format hint for the column metadata
	IsEnterprise     bool          // true if this metric requires Enterprise tier
	NeedsComparison  bool          // true if this metric needs a period-over-period comparison query
	ComparisonMetric string        // base metric to query for comparison (e.g. "cost")
	ComparisonShift  time.Duration // how far back to shift for the comparison period; 0 = use current range duration
}

// metricDefinitions is populated lazily by initMetricDefs (once).
var metricDefinitions map[string]metricDef
var metricDefsOnce sync.Once

func initMetricDefs() {
	metricDefinitions = map[string]metricDef{
		"requests": {
			Expr:   "SUM(request_count)",
			Label:  "Requests",
			Format: "number",
		},
		"cost": {
			Expr:   "SUM(total_cost)",
			IsCost: true,
			Label:  "Upstream Cost",
			Format: "currency",
		},
		"billable_cost": {
			Expr:   "CASE WHEN SUM(total_billable_cost) > 0 THEN SUM(total_billable_cost) ELSE SUM(total_cost) END",
			IsCost: true,
			Label:  "Billable Cost",
			Format: "currency",
		},
		"input_tokens": {
			Expr:   "SUM(input_tokens)",
			Label:  "Input Tokens",
			Format: "number",
		},
		"output_tokens": {
			Expr:   "SUM(output_tokens)",
			Label:  "Output Tokens",
			Format: "number",
		},
		"total_tokens": {
			Expr:   "SUM(input_tokens + output_tokens)",
			Label:  "Total Tokens",
			Format: "number",
		},
		"reasoning_tokens": {
			Expr:   "SUM(reasoning_tokens)",
			Label:  "Reasoning Tokens",
			Format: "number",
		},
		"cache_read_tokens": {
			Expr:   "SUM(cache_read_tokens)",
			Label:  "Cache Read Tokens",
			Format: "number",
		},
		// Billing observability (方案批次二 + KV-cache P2): creation-side cache
		// tokens and the tier/tool-carrying request counts.
		"cache_creation_tokens": {
			Expr:   "SUM(cache_creation_tokens)",
			Label:  "Cache Creation Tokens",
			Format: "number",
		},
		"tiered_requests": {
			Expr:   "SUM(tiered_requests)",
			Label:  "Tiered Requests",
			Format: "number",
		},
		"tool_requests": {
			Expr:   "SUM(tool_requests)",
			Label:  "Tool-Carrying Requests",
			Format: "number",
		},
		// Divisions carry a "* 1.0" numerator — here and in the rates below. On
		// SQLite both operands are INTEGERs otherwise and the result truncates
		// (3/8 → 0, 1234.625 → 1234); on PostgreSQL the sums are already numeric.
		"avg_latency": {
			Expr:   "CASE WHEN SUM(latency_samples) > 0 THEN SUM(total_latency_ms) * 1.0 / SUM(latency_samples) ELSE 0 END",
			Label:  "Avg Latency",
			Format: "ms",
		},
		"cost_per_1k": {
			Expr:   "CASE WHEN SUM(input_tokens + output_tokens) > 0 THEN SUM(total_cost) * 1.0 / SUM(input_tokens + output_tokens) * 1000 ELSE 0 END",
			IsCost: true,
			Label:  "Upstream Cost per 1K Tokens",
			Format: "currency",
		},
		"cost_per_request": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN SUM(total_cost) * 1.0 / SUM(request_count) ELSE 0 END",
			IsCost: true,
			Label:  "Upstream Cost per Request",
			Format: "currency",
		},
		"billable_cost_per_1k": {
			Expr:   "CASE WHEN SUM(input_tokens + output_tokens) > 0 THEN (CASE WHEN SUM(total_billable_cost) > 0 THEN SUM(total_billable_cost) ELSE SUM(total_cost) END) * 1.0 / SUM(input_tokens + output_tokens) * 1000 ELSE 0 END",
			IsCost: true,
			Label:  "Billable Cost per 1K Tokens",
			Format: "currency",
		},
		"billable_cost_per_request": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN (CASE WHEN SUM(total_billable_cost) > 0 THEN SUM(total_billable_cost) ELSE SUM(total_cost) END) * 1.0 / SUM(request_count) ELSE 0 END",
			IsCost: true,
			Label:  "Billable Cost per Request",
			Format: "currency",
		},
		// The rates divide with "* 1.0" (see avg_latency): a CAST(... AS DECIMAL)
		// numerator is still an INTEGER on SQLite, so that form truncated every
		// rate below 100% to 0.
		"error_rate": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN SUM(error_count) * 1.0 / SUM(request_count) ELSE 0 END",
			Label:  "Error Rate",
			Format: "percent",
		},
		"fallback_rate": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN SUM(fallback_count) * 1.0 / SUM(request_count) ELSE 0 END",
			Label:  "Fallback Rate",
			Format: "percent",
		},
		"retry_rate": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN SUM(retry_count) * 1.0 / SUM(request_count) ELSE 0 END",
			Label:  "Retry Rate",
			Format: "percent",
		},
		"guardrail_rate": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN SUM(guardrail_blocks) * 1.0 / SUM(request_count) ELSE 0 END",
			Label:  "Guardrail Block Rate",
			Format: "percent",
		},
		"cache_hit_rate": {
			Expr:   "CASE WHEN SUM(request_count) > 0 THEN SUM(cache_hits) * 1.0 / SUM(request_count) ELSE 0 END",
			Label:  "Cache Hit Rate",
			Format: "percent",
		},
		// Prompt-cache hit rate: the share of upstream input tokens served from
		// the provider's KV cache. Uses prompt_cache_input_tokens (cache_hit =
		// FALSE) when populated so gateway response-cache HIT rows never dilute
		// the denominator, falling back to input_tokens for pre-migration rows.
		"prompt_cache_hit_rate": {
			Expr:   "CASE WHEN SUM(prompt_cache_input_tokens) > 0 THEN SUM(cache_read_tokens) * 1.0 / SUM(prompt_cache_input_tokens) WHEN SUM(input_tokens) > 0 THEN SUM(cache_read_tokens) * 1.0 / SUM(input_tokens) ELSE 0 END",
			Label:  "Prompt Cache Hit Rate",
			Format: "percent",
		},
		"avg_ttft": {
			Expr:   "CASE WHEN SUM(first_token_samples) > 0 THEN SUM(total_first_token_ms) * 1.0 / SUM(first_token_samples) ELSE 0 END",
			Label:  "Avg TTFT",
			Format: "ms",
		},
		"io_ratio": {
			Expr:         "CASE WHEN SUM(output_tokens) > 0 THEN SUM(input_tokens) * 1.0 / SUM(output_tokens) ELSE 0 END",
			Label:        "I/O Ratio",
			Format:       "number",
			IsEnterprise: true,
		},
		"cost_change_pct": {
			Expr:             "0", // placeholder — computed post-query
			Label:            "Cost WoW Change",
			Format:           "percent",
			IsEnterprise:     true,
			NeedsComparison:  true,
			ComparisonMetric: "cost",
		},
		"cost_yoy_pct": {
			Expr:             "0", // placeholder
			Label:            "Cost YoY Change",
			Format:           "percent",
			IsEnterprise:     true,
			NeedsComparison:  true,
			ComparisonMetric: "cost",
			ComparisonShift:  365 * 24 * time.Hour,
		},
	}
}

func getMetricDefs() map[string]metricDef {
	metricDefsOnce.Do(initMetricDefs)
	return metricDefinitions
}

// ---------------------------------------------------------------------------
// Tool dimension (M3b) — datalens_tool_daily_metrics has its own column set,
// so tool queries carry a separate metric registry and SQL builder instead of
// grafting onto the usage-table path above.
// ---------------------------------------------------------------------------

var toolMetricDefs = map[string]metricDef{
	"mcp_calls": {
		Expr:   "SUM(mcp_calls)",
		Label:  "MCP Calls",
		Format: "number",
	},
	"mcp_errors": {
		Expr:   "SUM(mcp_errors)",
		Label:  "MCP Errors",
		Format: "number",
	},
	"mcp_blocked": {
		Expr:   "SUM(mcp_blocked)",
		Label:  "MCP Blocked",
		Format: "number",
	},
	"mcp_avg_duration": {
		Expr:   "CASE WHEN SUM(duration_samples) > 0 THEN SUM(total_duration_ms) * 1.0 / SUM(duration_samples) ELSE 0 END",
		Label:  "MCP Avg Duration",
		Format: "ms",
	},
	"tool_first_seen": {
		Expr:   "SUM(first_seen_count)",
		Label:  "New Tools",
		Format: "number",
	},
	"tool_changed": {
		Expr:   "SUM(definition_changed_count)",
		Label:  "Tool Definition Changes",
		Format: "number",
	},
	"tool_disappeared": {
		Expr:   "SUM(disappeared_count)",
		Label:  "Disappeared Tools",
		Format: "number",
	},
}

// toolMetricOrder is the order the catalog lists the tool metrics in: the
// call counters first, then the tool-lifecycle counters.
var toolMetricOrder = []string{
	"mcp_calls", "mcp_errors", "mcp_blocked", "mcp_avg_duration",
	"tool_first_seen", "tool_changed", "tool_disappeared",
}

// ToolMetricInfo is one line of the tool-metric catalog: the key a query asks
// for, and how a client shows the column.
type ToolMetricInfo struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Format string `json:"format,omitempty"`
}

// ToolMetricCatalog lists the metrics the tool rollup answers to, in a fixed
// order. It is what GET /admin/api/datalens/dimensions hands out under
// tool_metrics: the tool dimension carries this registry of its own, and the
// usage metrics listed beside it are rejected with it.
func ToolMetricCatalog() []ToolMetricInfo {
	out := make([]ToolMetricInfo, 0, len(toolMetricOrder))
	for _, k := range toolMetricOrder {
		d, ok := toolMetricDefs[k]
		if !ok {
			continue
		}
		out = append(out, ToolMetricInfo{Key: k, Label: d.Label, Format: d.Format})
	}
	return out
}

// isToolQuery reports whether the query touches the tool rollup table:
// a "tool" dimension/filter, or any tool metric.
func isToolQuery(p *QueryParams) bool {
	for _, d := range p.Dimensions {
		if d == "tool" {
			return true
		}
	}
	for _, m := range p.Metrics {
		if _, ok := toolMetricDefs[m]; ok {
			return true
		}
	}
	for _, f := range p.Filters {
		if f.Dimension == "tool" {
			return true
		}
	}
	return false
}

// buildToolFilterCondition is buildFilterCondition for the tool rollup, whose
// one extra filter is the team.
func buildToolFilterCondition(f Filter) (string, []any, error) {
	if f.Dimension != "team" {
		return buildFilterCondition(dimensionColumnMap[f.Dimension], f)
	}
	return toolTeamCondition(f)
}

// toolTeamOperators are the operators a team filter accepts with tool metrics.
var toolTeamOperators = map[string]bool{"eq": true, "neq": true, "in": true, "not_in": true}

// validateToolTeamFilter refuses an operator toolTeamCondition cannot read.
func validateToolTeamFilter(f Filter) error {
	if !toolTeamOperators[f.Operator] {
		return fmt.Errorf("operator %s is not available for the team filter with tool metrics (eq, neq, in, not_in)", f.Operator)
	}
	return nil
}

// toolTeamCondition reads a team filter on the tool rollup, which has no team
// column: a tool call is the team's when the key that made it is, by the
// key's current team — a key that changed teams takes its tool history along.
// The scope's "no team" value (-1) matches nothing, as no key carries it.
func toolTeamCondition(f Filter) (string, []any, error) {
	if err := validateToolTeamFilter(f); err != nil {
		return "", nil, err
	}
	teams, exclude := []any{f.Value}, f.Operator == "neq"
	if f.Operator == "in" || f.Operator == "not_in" {
		teams, exclude = f.Values, f.Operator == "not_in"
		if len(teams) == 0 {
			return "", nil, nil
		}
	}
	operator := "IN"
	if exclude {
		operator = "NOT IN"
	}
	return fmt.Sprintf("api_key_id %s (SELECT id FROM api_keys WHERE team_id IN (%s))",
		operator, strings.TrimSuffix(strings.Repeat("?,", len(teams)), ",")), teams, nil
}

// queryToolMetrics executes a query against datalens_tool_daily_metrics.
// Dimensions are limited to time/tool/key and granularity is daily or
// coarser — validateQueryParams enforces both before the query gets here.
func (s *PgMetricsStore) queryToolMetrics(ctx context.Context, params QueryParams) (*QueryResult, error) {
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	start := time.Now()

	rangeStart, rangeEnd, err := resolveTimeRange(&params.TimeRange)
	if err != nil {
		return nil, fmt.Errorf("resolve time range: %w", err)
	}
	rangeStart, rangeEnd = alignDailyRange(rangeStart, rangeEnd)

	gran := params.Granularity
	if gran == "" {
		gran = "day"
	}
	timeExpr := s.d.DateTrunc(gran, "day_bucket")

	var selectCols []string
	var groupCols []string
	var columnMeta []ColumnMeta

	selectCols = append(selectCols, timeExpr+" AS time_bucket")
	groupCols = append(groupCols, timeExpr)
	columnMeta = append(columnMeta, ColumnMeta{Key: "time_bucket", Label: "Time", Type: "time"})

	dims := make([]string, 0, len(params.Dimensions))
	for _, d := range params.Dimensions {
		if d != "time" {
			dims = append(dims, d)
		}
	}
	for _, dim := range dims {
		col := dimensionColumnMap[dim]
		selectCols = append(selectCols, col)
		groupCols = append(groupCols, col)
		columnMeta = append(columnMeta, ColumnMeta{Key: dim, Label: dimLabel(dim), Type: "dimension"})
	}
	for _, m := range params.Metrics {
		def := toolMetricDefs[m]
		selectCols = append(selectCols, def.Expr+" AS "+m)
		columnMeta = append(columnMeta, ColumnMeta{Key: m, Label: def.Label, Type: "metric", Format: def.Format})
	}

	var whereConds []string
	var whereArgs []any
	if params.OrgID > 0 {
		whereConds = append(whereConds, "org_id = ?")
		whereArgs = append(whereArgs, params.OrgID)
	}
	whereConds = append(whereConds, "day_bucket >= ?")
	whereArgs = append(whereArgs, rangeStart)
	whereConds = append(whereConds, "day_bucket < ?")
	whereArgs = append(whereArgs, rangeEnd)

	for _, f := range params.Filters {
		cond, args, err := buildToolFilterCondition(f)
		if err != nil {
			return nil, invalidf("filter %s: %s", f.Dimension, err)
		}
		if cond != "" {
			whereConds = append(whereConds, cond)
			whereArgs = append(whereArgs, args...)
		}
	}

	sql := fmt.Sprintf("SELECT %s FROM datalens_tool_daily_metrics WHERE %s",
		strings.Join(selectCols, ", "), strings.Join(whereConds, " AND "))
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql += orderByClause(params)
	if params.Limit > 0 {
		sql += fmt.Sprintf(" LIMIT %d", params.Limit)
	}

	var rows []map[string]any
	if rows, err = scanMaps(queryCtx, s.db, sql, whereArgs, columnMeta); err != nil {
		return nil, fmt.Errorf("execute tool query: %w", err)
	}

	if err := s.resolveDimensionNames(queryCtx, rows, params.Dimensions); err != nil {
		return nil, fmt.Errorf("resolve dimension names: %w", err)
	}

	meta := QueryMeta{
		QueryTimeMs: int(time.Since(start).Milliseconds()),
		DataSource:  "datalens_tool_daily_metrics",
	}
	s.enrichMeta(queryCtx, &meta)

	return &QueryResult{
		Columns: columnMeta,
		Rows:    rows,
		Total:   len(rows),
		Meta:    meta,
	}, nil
}

// ---------------------------------------------------------------------------
// PgMetricsStore — PostgreSQL implementation of MetricsStore
// ---------------------------------------------------------------------------

// PgMetricsStore implements MetricsStore backed by PostgreSQL pre-aggregation tables.
type PgMetricsStore struct {
	db       *gorm.DB
	d        dialect.Dialect
	dimCache sync.Map // dimension ID→name cache: "team:123" → "Engineering"
	// onTheFly aggregates usage_logs for a query no pre-aggregation level
	// covers (queryOnTheFly); nil until SetOnTheFlySource wires it.
	onTheFly OnTheFlySource
}

// NewPgMetricsStore creates a new PgMetricsStore.
func NewPgMetricsStore(db *gorm.DB, d dialect.Dialect) *PgMetricsStore {
	return &PgMetricsStore{db: db, d: d}
}

// ---------------------------------------------------------------------------
// Query — core SQL-building logic
// ---------------------------------------------------------------------------

// Query answers a DataLens query.
//
// A query whose dimensions and filters all sit in one pre-aggregation level
// reads that level: the hourly rows, or — for day and coarser granularities —
// the daily rows with the newest days, which the daily table does not hold
// yet, summed up from the hourly table.
//
// Anything else is aggregated from usage_logs on the fly (queryOnTheFly): a
// dimension combination no level carries, a filter whose column the level
// does not have (which is what a team-scoped caller's team filter is on
// every non-team level), or a dimension only usage_logs has.
func (s *PgMetricsStore) Query(ctx context.Context, params QueryParams) (*QueryResult, error) {
	// Backend-side timeout safety net — don't hang beyond 15s even if client is slow.
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	start := time.Now()
	slog.Debug("datalens store.Query entered", "orgID", params.OrgID, "dimensions", params.Dimensions, "metrics", params.Metrics)

	// 1. Validate inputs.
	if err := validateQueryParams(&params); err != nil {
		return nil, err
	}

	// 1b. Tool-dimension queries (M3b) target a separate rollup table with
	// its own column set — route them before the usage-table SQL assembly.
	if isToolQuery(&params) {
		return s.queryToolMetrics(ctx, params)
	}

	// 2. Resolve time range to concrete start/end.
	rangeStart, rangeEnd, err := resolveTimeRange(&params.TimeRange)
	if err != nil {
		return nil, fmt.Errorf("resolve time range: %w", err)
	}

	// 3. Pick the source. A level answers the query only if it has every
	// column the query groups or filters by.
	needed := neededDimensions(params.Dimensions, params.Filters)
	aggLevel := resolveAggLevel(needed)
	if aggLevel == "" || hasAny(needed, onTheFlyOnlyDimensions) {
		return s.queryOnTheFly(queryCtx, params, rangeStart, rangeEnd, start)
	}

	gran := granularityOf(params)
	table := "datalens_daily_metrics"
	if gran == "hour" {
		table = "datalens_hourly_metrics"
	} else {
		rangeStart, rangeEnd = alignDailyRange(rangeStart, rangeEnd)
	}
	slog.Debug("datalens query: resolved agg level", "aggLevel", aggLevel, "table", table,
		"dimensions", params.Dimensions, "timeMs", time.Since(start).Milliseconds())

	// 4. Currency resolution removed (single-currency design): every row is
	// denominated in the deployment's fixed billing_currency, cost metrics
	// aggregate plain SUM(total_cost), and the meta echoes the platform
	// currency for display.
	defs := getMetricDefs()
	primaryCurrency := settings.PlatformCurrency()

	// 5. Build SELECT columns: the time bucket, the dimensions and the
	// metrics, over a source whose bucket column is bkt.
	selectCols, groupCols, columnMeta := queryProjection(params, defs, s.d.DateTrunc(gran, "bkt"))

	// 6. The row set, and the dimension filters over it.
	source := func(from, to time.Time) (string, []any) {
		return s.preAggSource(params, aggLevel, gran, from, to)
	}
	srcSQL, srcArgs := source(rangeStart, rangeEnd)
	whereSQL, whereArgs, err := whereClause(params, "")
	if err != nil {
		return nil, err
	}

	// 7. Build full SQL.
	sql := fmt.Sprintf("SELECT %s FROM (%s) src%s",
		strings.Join(selectCols, ", "),
		srcSQL,
		whereSQL,
	)

	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}

	sql += orderByClause(params)

	// LIMIT
	if params.Limit > 0 {
		sql += fmt.Sprintf(" LIMIT %d", params.Limit)
	}

	// 8. Execute.
	slog.Debug("datalens query: executing main SQL", "table", table, "aggLevel", aggLevel, "timeMs", time.Since(start).Milliseconds())
	slog.Debug("datalens query: SQL detail", "sql", sql, "args", srcArgs)
	var rows []map[string]any
	if rows, err = scanMaps(queryCtx, s.db, sql, append(srcArgs, whereArgs...), columnMeta); err != nil {
		return nil, fmt.Errorf("execute query: %w", err)
	}
	slog.Debug("datalens query: main SQL done", "rows", len(rows), "timeMs", time.Since(start).Milliseconds())

	// 8b. Period-over-period comparison for Enterprise metrics.
	if err := s.computeComparisonMetrics(queryCtx, params, defs, source, whereSQL, whereArgs, rangeStart, rangeEnd, rows); err != nil {
		return nil, fmt.Errorf("compute comparison metrics: %w", err)
	}
	slog.Debug("datalens query: comparison metrics done", "timeMs", time.Since(start).Milliseconds())

	// 9. Resolve dimension names (ID → display name).
	if err := s.resolveDimensionNames(queryCtx, rows, params.Dimensions); err != nil {
		return nil, fmt.Errorf("resolve dimension names: %w", err)
	}
	slog.Debug("datalens query: dimension names resolved", "timeMs", time.Since(start).Milliseconds())

	// 10. Build aggregation status metadata.
	meta := QueryMeta{
		QueryTimeMs: int(time.Since(start).Milliseconds()),
		DataSource:  table,
		Currency:    primaryCurrency,
	}
	s.enrichMeta(queryCtx, &meta)

	return &QueryResult{
		Columns: columnMeta,
		Rows:    rows,
		Total:   len(rows),
		Meta:    meta,
	}, nil
}

// QueryDrillDown translates the drill-down path into QueryParams filters
// and delegates to Query.
func (s *PgMetricsStore) QueryDrillDown(ctx context.Context, params DrillDownParams) (*QueryResult, error) {
	return s.Query(ctx, drillQueryParams(params))
}

// drillQueryParams is a drill-down as a query: grouped by the target
// dimension, filtered by the path's steps and the request's other filters.
// The console sends each step again as an eq filter; a condition the path
// already carries is kept once.
func drillQueryParams(params DrillDownParams) QueryParams {
	qp := QueryParams{
		OrgID:       params.OrgID,
		Dimensions:  []string{params.TargetDim},
		Metrics:     params.Metrics,
		TimeRange:   params.TimeRange,
		Granularity: "day",
	}
	for _, step := range params.Path {
		qp.Filters = append(qp.Filters, Filter{
			Dimension: step.Dimension,
			Operator:  "eq",
			Value:     step.Value,
		})
	}
	for _, f := range params.Filters {
		if f.Operator == "eq" {
			dup := false
			for _, step := range params.Path {
				if step.Dimension == f.Dimension && step.Value == f.Value {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
		}
		qp.Filters = append(qp.Filters, f)
	}
	return qp
}

// GetTimeRange returns the earliest and latest data timestamps for an org,
// or zero times while it has no aggregated rows — a fresh deployment before
// the first aggregation run, or an organization without traffic. MIN and MAX
// over no rows are NULL, which does not scan into time.Time.
// orgID == 0 (super admin) scans all orgs.
func (s *PgMetricsStore) GetTimeRange(ctx context.Context, orgID int64) (start, end time.Time, err error) {
	var minVal, maxVal sql.NullTime
	query := "SELECT MIN(hour_bucket), MAX(hour_bucket) FROM datalens_hourly_metrics"
	var row *sql.Row
	if orgID > 0 {
		row = s.db.WithContext(ctx).Raw(query+" WHERE org_id = ?", orgID).Row()
	} else {
		row = s.db.WithContext(ctx).Raw(query).Row()
	}
	if err := row.Scan(&minVal, &maxVal); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("scan time range: %w", err)
	}
	return minVal.Time, maxVal.Time, nil
}

// GetAggStatus returns aggregation health for all levels.
func (s *PgMetricsStore) GetAggStatus(ctx context.Context) (*AggregationStatus, error) {
	var statuses []model.DataLensAggStatus
	if err := s.db.WithContext(ctx).Order("agg_level, agg_type").Find(&statuses).Error; err != nil {
		return nil, fmt.Errorf("query agg status: %w", err)
	}

	levels := make([]AggLevelStatus, 0, len(statuses))
	for _, s := range statuses {
		t := s.LastSuccessAt
		levels = append(levels, AggLevelStatus{
			Level:          s.AggLevel,
			Type:           s.AggType,
			LastSuccessAt:  &t,
			LastDurationMs: s.LastDurationMs,
			RowsAffected:   s.RowsAffected,
			ErrorMessage:   s.ErrorMessage,
		})
	}

	return &AggregationStatus{Levels: levels}, nil
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// resolveDimensionNames replaces numeric IDs with display names for
// team_id, api_key_id, provider_id and the attribution owners. An id whose
// row is deleted stays a number.
func (s *PgMetricsStore) resolveDimensionNames(ctx context.Context, rows []map[string]any, dimensions []string) error {
	for _, dim := range dimensions {
		switch dim {
		case "team":
			if err := s.resolveDimIDs(ctx, rows, "team", "teams", "id", "display_name"); err != nil {
				return err
			}
		case "key":
			if err := s.resolveDimIDs(ctx, rows, "key", "api_keys", "id", "name"); err != nil {
				return err
			}
		case "provider":
			if err := s.resolveDimIDs(ctx, rows, "provider", "providers", "id", "display_name"); err != nil {
				return err
			}
		case "user":
			if err := s.resolveDimIDs(ctx, rows, "user", "users", "id", "COALESCE(NULLIF(display_name, ''), username)"); err != nil {
				return err
			}
		case "project":
			if err := s.resolveDimIDs(ctx, rows, "project", "projects", "id", "name"); err != nil {
				return err
			}
		case "cost_center":
			if err := s.resolveDimIDs(ctx, rows, "cost_center", "cost_centers", "id", "name"); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveDimIDs looks up display names for a single dimension column,
// using an in-memory cache with 5-minute TTL.
func (s *PgMetricsStore) resolveDimIDs(ctx context.Context, rows []map[string]any, dim, table, idCol, nameCol string) error {
	// Collect unique IDs that need lookup. A name served from the cache goes
	// straight into the result map — a cache hit must not skip the rewrite
	// below, or the second query inside the TTL returns bare IDs.
	colKey := dimensionColumnMap[dim] // e.g. "team_id"
	nameMap := map[int64]string{}
	var toLookup []any
	seen := map[any]bool{}
	for _, row := range rows {
		id, ok := row[colKey]
		if !ok || id == nil {
			continue
		}
		if !seen[id] {
			seen[id] = true

			// Check cache first.
			cacheKey := fmt.Sprintf("%s:%v", dim, id)
			if cached, ok := s.dimCache.Load(cacheKey); ok {
				entry := cached.(dimCacheEntry)
				if time.Since(entry.cachedAt) < 5*time.Minute {
					if idInt, ok := dimIDInt(id); ok {
						nameMap[idInt] = entry.name
					}
					continue
				}
				s.dimCache.Delete(cacheKey)
			}
			toLookup = append(toLookup, id)
		}
	}
	if len(toLookup) > 0 {
		// Batch lookup from DB.
		type nameRow struct {
			ID   int64
			Name string
		}
		var nameRows []nameRow
		err := s.db.WithContext(ctx).Raw(
			fmt.Sprintf("SELECT %s AS id, %s AS name FROM %s WHERE %s IN (?) AND deleted_at IS NULL",
				idCol, nameCol, table, idCol),
			toLookup,
		).Scan(&nameRows).Error
		if err != nil {
			return err
		}

		// Populate cache.
		for _, nr := range nameRows {
			nameMap[nr.ID] = nr.Name
			cacheKey := fmt.Sprintf("%s:%d", dim, nr.ID)
			s.dimCache.Store(cacheKey, dimCacheEntry{name: nr.Name, cachedAt: time.Now()})
		}
	}

	// Replace IDs with names in result rows.
	for _, row := range rows {
		id, ok := row[colKey]
		if !ok || id == nil {
			continue
		}
		idInt, ok := dimIDInt(id)
		if !ok {
			continue
		}
		if name, found := nameMap[idInt]; found {
			row[dim] = name
		}
	}
	return nil
}

// dimIDInt is the integer behind an ID cell, however the driver returned it.
func dimIDInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

// dimCacheEntry stores a cached dimension name with its TTL timestamp.
type dimCacheEntry struct {
	name     string
	cachedAt time.Time
}

// enrichMeta populates QueryMeta with lastAggregatedAt and staleWarning.
func (s *PgMetricsStore) enrichMeta(ctx context.Context, meta *QueryMeta) {
	var statuses []model.DataLensAggStatus
	if err := s.db.WithContext(ctx).Find(&statuses).Error; err != nil || len(statuses) == 0 {
		return
	}

	// Find the earliest last_success_at across all levels.
	var earliest time.Time
	for _, st := range statuses {
		if earliest.IsZero() || st.LastSuccessAt.Before(earliest) {
			earliest = st.LastSuccessAt
		}
	}
	if !earliest.IsZero() {
		meta.LastAggregatedAt = earliest.UTC().Format(time.RFC3339)
		// Stale if last aggregation was more than 2 hours ago.
		if time.Since(earliest) > 2*time.Hour {
			meta.StaleWarning = true
		}
	}
}

// computeComparisonMetrics handles period-over-period Enterprise metrics.
// For each requested metric with NeedsComparison=true, it executes a second
// query over the previous period — from the same source as the main query,
// for the shifted window — matches rows by dimension values, and writes the
// relative change as a fraction of the previous value (0.5 = up half), the
// same scale as every other percent-format metric.
func (s *PgMetricsStore) computeComparisonMetrics(
	ctx context.Context,
	params QueryParams,
	defs map[string]metricDef,
	source func(from, to time.Time) (string, []any),
	whereSQL string,
	whereArgs []any,
	rangeStart, rangeEnd time.Time,
	rows []map[string]any,
) error {
	// Collect comparison metrics that were actually requested.
	type comparisonSpec struct {
		metricKey  string
		baseMetric string
		shift      time.Duration
	}
	var comparisons []comparisonSpec
	for _, m := range params.Metrics {
		def := defs[m]
		if def.NeedsComparison {
			comparisons = append(comparisons, comparisonSpec{
				metricKey:  m,
				baseMetric: def.ComparisonMetric,
				shift:      def.ComparisonShift,
			})
		}
	}
	if len(comparisons) == 0 {
		return nil
	}

	duration := rangeEnd.Sub(rangeStart)

	for _, comp := range comparisons {
		// Determine previous period range.
		var prevStart, prevEnd time.Time
		if comp.shift > 0 {
			// Fixed shift (e.g. YoY = 365 days).
			prevStart = rangeStart.Add(-comp.shift)
			prevEnd = rangeStart
		} else {
			// WoW: shift back by the current range duration.
			prevStart = rangeStart.Add(-duration)
			prevEnd = rangeStart
		}

		slog.Debug("datalens comparison query",
			"metric", comp.metricKey,
			"prev_start", prevStart,
			"prev_end", prevEnd,
		)

		// Build a minimal query for just the base metric over the previous period.
		baseDef, ok := defs[comp.baseMetric]
		if !ok {
			return fmt.Errorf("comparison base metric %q not found", comp.baseMetric)
		}

		var prevSelectCols []string
		var prevGroupCols []string

		// Dimension columns (same as main query — skip "time" pseudo-dimension).
		for _, dim := range params.Dimensions {
			if dim == "time" {
				continue
			}
			col := dimensionColumnMap[dim]
			prevSelectCols = append(prevSelectCols, col)
			prevGroupCols = append(prevGroupCols, col)
		}
		prevSelectCols = append(prevSelectCols, baseDef.Expr+" AS "+comp.baseMetric)

		// The previous period reads the same level, filters and scope as the
		// main query — only the window moves. A daily-granularity window is
		// widened to whole days like the main one.
		if params.Granularity != "hour" {
			prevStart, prevEnd = alignDailyRange(prevStart, prevEnd)
		}
		prevSrcSQL, prevSrcArgs := source(prevStart, prevEnd)
		prevSQL := fmt.Sprintf("SELECT %s FROM (%s) src%s",
			strings.Join(prevSelectCols, ", "),
			prevSrcSQL,
			whereSQL,
		)
		if len(prevGroupCols) > 0 {
			prevSQL += " GROUP BY " + strings.Join(prevGroupCols, ", ")
		}

		prevColumns := []ColumnMeta{{Key: comp.baseMetric, Type: "metric"}}
		prevRows, err := scanMaps(ctx, s.db, prevSQL, append(prevSrcArgs, whereArgs...), prevColumns)
		if err != nil {
			return fmt.Errorf("execute comparison query for %s: %w", comp.metricKey, err)
		}

		// Build lookup from dimension values → previous period value.
		prevLookup := make(map[string]float64)
		for _, pr := range prevRows {
			key := dimensionRowKey(pr, params.Dimensions)
			prevLookup[key] = toFloat64(pr[comp.baseMetric])
		}

		// Compute percentage change and add to each row.
		for _, row := range rows {
			key := dimensionRowKey(row, params.Dimensions)
			prevVal := prevLookup[key]
			curVal := toFloat64(row[comp.baseMetric])
			if prevVal != 0 {
				row[comp.metricKey] = (curVal - prevVal) / prevVal
			} else {
				row[comp.metricKey] = float64(0)
			}
		}
	}
	return nil
}

// dimensionRowKey builds a composite key from dimension column values in a row.
func dimensionRowKey(row map[string]any, dimensions []string) string {
	parts := make([]string, 0, len(dimensions))
	for _, dim := range dimensions {
		if dim == "time" {
			continue
		}
		col := dimensionColumnMap[dim]
		v := row[col]
		if v == nil {
			parts = append(parts, "")
		} else {
			parts = append(parts, fmt.Sprintf("%v", v))
		}
	}
	return strings.Join(parts, "|")
}

// toFloat64 converts a numeric value from GORM's map[string]any scan to float64.
func toFloat64(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case int:
		return float64(n)
	default:
		return 0
	}
}

// ---------------------------------------------------------------------------
// Validation & SQL helpers (package-level)
// ---------------------------------------------------------------------------

// allowedGranularities and allowedSortOrders bound two request fields that
// are spelled into SQL (date_trunc('<granularity>', …), ORDER BY … <order>):
// a value outside its set is refused, never interpolated.
var allowedGranularities = map[string]bool{"": true, "hour": true, "day": true, "week": true, "month": true}

var allowedSortOrders = map[string]bool{"": true, "asc": true, "desc": true}

// MaxQueryLimit is the most rows one query returns. An export may raise it
// (QueryParams.ExportRowCap).
const MaxQueryLimit = 10000

func (p *QueryParams) limitCeiling() int {
	if p.ExportRowCap > 0 {
		return p.ExportRowCap
	}
	return MaxQueryLimit
}

// validateQueryParams enforces query complexity limits and input safety.
// Every failure is a QueryValidationError — the caller's mistake, which the
// handlers answer with 400 rather than 500.
func validateQueryParams(p *QueryParams) error {
	if len(p.Dimensions) > 3 {
		return invalidf("too many dimensions (max 3, got %d)", len(p.Dimensions))
	}
	if len(p.Metrics) > 6 {
		return invalidf("too many metrics (max 6, got %d)", len(p.Metrics))
	}
	if len(p.Filters) > 10 {
		return invalidf("too many filters (max 10, got %d)", len(p.Filters))
	}
	if p.Limit > p.limitCeiling() {
		return invalidf("limit too large (max %d, got %d)", p.limitCeiling(), p.Limit)
	}
	if !allowedGranularities[p.Granularity] {
		return invalidf("invalid granularity %q (hour, day, week or month)", p.Granularity)
	}
	if !allowedSortOrders[p.SortOrder] {
		return invalidf("invalid sort order %q (asc or desc)", p.SortOrder)
	}

	tool := isToolQuery(p)
	// The tool rollup is daily: an hour bucket would be silently wrong.
	if tool && p.Granularity == "hour" {
		return invalidf("tool metrics are daily-granularity only")
	}

	// Validate dimension names against whitelist. A dimension may appear once:
	// twice would select the same column twice.
	// "time" is a pseudo-dimension — it's always present as time_bucket, so skip it.
	seenDims := map[string]bool{}
	for _, d := range p.Dimensions {
		if d == "time" {
			continue
		}
		if seenDims[d] {
			return invalidf("duplicate dimension: %s", d)
		}
		seenDims[d] = true
		if tool {
			if d != "tool" && d != "key" {
				return invalidf("dimension %q cannot be combined with tool metrics (allowed: tool, key)", d)
			}
			continue
		}
		if !queryableDimensions[d] {
			if _, known := dimensionColumnMap[d]; !known {
				return invalidf("unknown dimension: %s", d)
			}
			return invalidf("dimension %q is not available in DataLens", d)
		}
	}

	// Validate metrics against their registry.
	for _, m := range p.Metrics {
		if tool {
			if _, ok := toolMetricDefs[m]; !ok {
				return invalidf("metric %q is not available for the tool dimension", m)
			}
			continue
		}
		if _, ok := getMetricDefs()[m]; !ok {
			return invalidf("unknown metric: %s", m)
		}
	}

	// Validate filter dimensions and operators.
	for _, f := range p.Filters {
		if tool {
			if f.Dimension == "team" {
				// Read through the team's keys: toolTeamCondition.
				if err := validateToolTeamFilter(f); err != nil {
					return invalidf("filter team: %s", err)
				}
			} else if f.Dimension != "tool" && f.Dimension != "key" {
				return invalidf("filter dimension %q cannot be combined with tool metrics (allowed: tool, key, team)", f.Dimension)
			}
		} else if _, ok := dimensionColumnMap[f.Dimension]; !ok {
			return invalidf("unknown filter dimension: %s", f.Dimension)
		}
		if !allowedOperators[f.Operator] {
			return invalidf("invalid filter operator: %s", f.Operator)
		}
		if err := validateFilterValue(f); err != nil {
			return invalidf("filter %s: %s", f.Dimension, err)
		}
	}
	return validateSortBy(p)
}

// idDimensions are stored as an id column (team_id, user_id, …): a filter on
// one of them compares with whole numbers only.
var idDimensions = map[string]bool{"team": true, "key": true, "provider": true, "user": true, "project": true, "cost_center": true}

// validateFilterValue refuses a value the column cannot be compared with.
// Values are bound as parameters, so nothing can be injected through them —
// but an id column compared with anything but a whole number would reach the
// database and fail there with a type error (SQLSTATE 22P02), a 500 for what
// is a bad request.
func validateFilterValue(f Filter) error {
	if !idDimensions[f.Dimension] {
		return nil
	}
	values := []any{f.Value}
	switch f.Operator {
	case "is_null", "is_not_null":
		return nil
	case "in", "not_in", "between":
		values = f.Values
	}
	for _, v := range values {
		if !isWholeNumber(v) {
			return fmt.Errorf("operator %s needs a whole-number value, got %v", f.Operator, v)
		}
	}
	return nil
}

// isWholeNumber reads a filter value the way JSON brings it in — a number or
// a string of digits — or an int from Go code.
func isWholeNumber(v any) bool {
	switch x := v.(type) {
	case int, int32, int64:
		return true
	case float64:
		return !math.IsNaN(x) && x == math.Trunc(x) && x >= -(1<<62) && x <= 1<<62
	case string:
		_, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return err == nil
	}
	return false
}

// validateSortBy checks a sort key: it is spelled into ORDER BY, so it must
// name a column the query selects — the time bucket, a dimension it groups
// by, or a metric it asked for. Sorting by a dimension that is only filtered
// on is refused too: SQL rejects it (not in GROUP BY), and that would be a
// 500 for what is a bad request.
func validateSortBy(p *QueryParams) error {
	if p.SortBy == "" || p.SortBy == "time_bucket" {
		return nil
	}
	for _, d := range p.Dimensions {
		if d == p.SortBy && d != "time" {
			return nil
		}
	}
	for _, m := range p.Metrics {
		if m == p.SortBy {
			return nil
		}
	}
	return invalidf("invalid sort_by %q (the time bucket, a grouped dimension or a requested metric)", p.SortBy)
}

// scanMaps runs a raw query and returns one map per row, keyed by SQL column
// name. It does not use gorm's Scan(&[]map[string]any): that path fixes every
// row's Go types from the FIRST row's column types, and a SQLite value's type
// is per value — when the first row held 0 (INTEGER) and a later row 1.5
// (REAL), the whole query failed with "converting float64 to int64". Here each
// row carries what the driver returns for it: text as string, metric columns
// that arrive as text (PostgreSQL NUMERIC) as float64, NULL columns absent.
// The one exception is the time bucket, which is put in the statistics time
// zone (bucketInStatsZone).
func scanMaps(ctx context.Context, db *gorm.DB, query string, args []any, columns []ColumnMeta) ([]map[string]any, error) {
	rows, err := db.WithContext(ctx).Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	isMetric := make([]bool, len(names))
	isBucket := make([]bool, len(names))
	for i, name := range names {
		for _, c := range columns {
			if c.Key == name {
				isMetric[i] = c.Type == "metric"
				isBucket[i] = c.Type == "time"
				break
			}
		}
	}

	result := []map[string]any{}
	values := make([]any, len(names))
	targets := make([]any, len(names))
	for i := range values {
		targets[i] = &values[i]
	}
	for rows.Next() {
		for i := range values {
			values[i] = nil
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(names))
		for i, name := range names {
			v := values[i]
			if v == nil {
				continue
			}
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			if isMetric[i] {
				if s, ok := v.(string); ok {
					if f, err := strconv.ParseFloat(s, 64); err == nil {
						v = f
					}
				}
			}
			if isBucket[i] {
				v = bucketInStatsZone(v)
			}
			row[name] = v
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// bucketInStatsZone puts a time bucket in the statistics time zone. Buckets
// are cut in that zone, but a driver hands a timestamptz back in the process's
// own zone, so the offset a client read depended on where the server ran: a
// process in UTC labelled the Shanghai day 12-13 as 2026-12-12T16:00. With the
// zone's own offset on it, the date part of the value is the day the rows were
// bucketed by. A value that is not a time (SQLite's text) is returned as is.
func bucketInStatsZone(v any) any {
	t, ok := v.(time.Time)
	if !ok {
		return v
	}
	return t.In(statsLocation())
}

// alignDailyRange widens a [start, end) range to whole UTC days for the daily
// tables. day_bucket is a DATE: PostgreSQL truncates a time.Time bound to that
// date, so "day_bucket < end" dropped the end day — and with it today from
// every preset range (end = now) — while SQLite compared the full timestamp
// and dropped a start day that began mid-day. With both bounds on UTC
// midnights a day is in range on either dialect when it overlaps [start, end).
func alignDailyRange(start, end time.Time) (time.Time, time.Time) {
	utcMidnight := func(t time.Time) time.Time {
		u := t.UTC()
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	}
	alignedStart := utcMidnight(start)
	alignedEnd := utcMidnight(end)
	if alignedEnd.Before(end) {
		alignedEnd = alignedEnd.AddDate(0, 0, 1)
	}
	return alignedStart, alignedEnd
}

// resolveTimeRange converts a TimeRange (preset/relative/absolute) to concrete
// times in the statistics time zone so month boundaries ("this_month",
// "last_month") and rolling day windows align with the Usage page and audit
// date filters even when UTC is still in the previous calendar day/month.
func resolveTimeRange(tr *TimeRange) (start, end time.Time, err error) {
	return resolveTimeRangeAt(tr, time.Now().In(statsLocation()))
}

func resolveTimeRangeAt(tr *TimeRange, now time.Time) (start, end time.Time, err error) {
	if tr.Type == "absolute" && tr.Start != nil && tr.End != nil {
		return *tr.Start, *tr.End, nil
	}

	loc := now.Location()
	if tr.Type == "preset" || tr.Type == "" {
		switch tr.Preset {
		case "last_7d":
			return now.AddDate(0, 0, -7), now, nil
		case "last_30d":
			return now.AddDate(0, 0, -30), now, nil
		case "last_90d":
			return now.AddDate(0, 0, -90), now, nil
		case "this_month":
			startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
			return startOfMonth, now, nil
		case "last_month":
			startOfLastMonth := time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, loc)
			endOfLastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
			return startOfLastMonth, endOfLastMonth, nil
		default:
			// Default to last 30 days if no preset specified.
			return now.AddDate(0, 0, -30), now, nil
		}
	}

	return now.AddDate(0, 0, -30), now, nil
}

// buildFilterCondition constructs a parameterized SQL condition for a filter.
// Returns the condition string and arguments, or an error for unsupported operators.
func buildFilterCondition(col string, f Filter) (string, []any, error) {
	switch f.Operator {
	case "eq":
		return col + " = ?", []any{f.Value}, nil
	case "neq":
		return col + " != ?", []any{f.Value}, nil
	case "gt":
		return col + " > ?", []any{f.Value}, nil
	case "gte":
		return col + " >= ?", []any{f.Value}, nil
	case "lt":
		return col + " < ?", []any{f.Value}, nil
	case "lte":
		return col + " <= ?", []any{f.Value}, nil
	case "in":
		if len(f.Values) == 0 {
			return "", nil, nil
		}
		placeholders := strings.Repeat("?,", len(f.Values))
		placeholders = placeholders[:len(placeholders)-1] // trim trailing comma
		return col + " IN (" + placeholders + ")", f.Values, nil
	case "not_in":
		if len(f.Values) == 0 {
			return "", nil, nil
		}
		placeholders := strings.Repeat("?,", len(f.Values))
		placeholders = placeholders[:len(placeholders)-1]
		return col + " NOT IN (" + placeholders + ")", f.Values, nil
	case "between":
		if len(f.Values) < 2 {
			return "", nil, nil
		}
		return col + " BETWEEN ? AND ?", []any{f.Values[0], f.Values[1]}, nil
	case "is_null":
		return col + " IS NULL", nil, nil
	case "is_not_null":
		return col + " IS NOT NULL", nil, nil
	default:
		return "", nil, fmt.Errorf("unsupported operator: %s", f.Operator)
	}
}

// dimLabel returns a human-readable label for a dimension key.
func dimLabel(dim string) string {
	switch dim {
	case "model":
		return "Model"
	case "team":
		return "Team"
	case "key":
		return "API Key"
	case "provider":
		return "Provider"
	case "route":
		return "Route"
	case "status":
		return "Status"
	case "error_type":
		return "Error Type"
	case "agent":
		return "Agent"
	case "tool":
		return "Tool"
	case "user":
		return "User"
	case "project":
		return "Project"
	case "cost_center":
		return "Cost Center"
	default:
		return dim
	}
}

// levelDimensions is what each pre-aggregation level carries, in DataLens
// dimension names. It is the read side of service.DefaultLevels — the
// aggregator writes one row set per level — and TestDefaultLevels_QuerySideReadsEveryLevel
// pins the two together: a level missing or misspelled here reads no rows at
// runtime. "time" is the bucket and "status" sits in every level, so neither
// is listed.
var levelDimensions = []struct {
	level string
	dims  []string
}{
	{"global", nil},
	{"by_model", []string{"model"}},
	{"by_team", []string{"team"}},
	{"by_provider", []string{"provider"}},
	{"by_key", []string{"key"}},
	{"team_model", []string{"team", "model"}},
	{"key_model", []string{"key", "model"}},
	{"by_user", []string{"user"}},
	{"by_project", []string{"project"}},
	{"by_cost_center", []string{"cost_center"}},
}

// resolveAggLevel picks the pre-aggregation level that carries exactly the
// given dimensions. The pre-agg tables hold one row set per level, and a
// query must read the one that has every column it groups or filters by —
// any other level either sums the same requests several times over or has
// that column NULL throughout. "time" and "status" sit in every level and
// decide nothing here.
//
// The result is "" when no level carries them all. Such a query used to fall
// back to the level of one of its dimensions and answer with the other
// columns empty; it is now aggregated from usage_logs on the fly
// (queryOnTheFly).
func resolveAggLevel(dims []string) string {
	need := map[string]bool{}
	for _, d := range dims {
		if d != "time" && d != "status" {
			need[d] = true
		}
	}
	for _, lv := range levelDimensions {
		if len(lv.dims) == len(need) && coversAll(lv.dims, need) {
			return lv.level
		}
	}
	return ""
}

// coversAll reports whether every dimension in dims is wanted (dims has no
// duplicates, so lengths equal means the sets are the same).
func coversAll(dims []string, need map[string]bool) bool {
	for _, d := range dims {
		if !need[d] {
			return false
		}
	}
	return true
}

// AggLevelFor is resolveAggLevel for callers outside the repository. It
// exists so the service package can check its level table against the level
// a query reads (service imports repository, so not the other way round).
func AggLevelFor(dims []string) string { return resolveAggLevel(dims) }
