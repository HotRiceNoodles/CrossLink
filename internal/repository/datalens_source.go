package repository

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/settings"
)

// ---------------------------------------------------------------------------
// Caller errors
// ---------------------------------------------------------------------------

// QueryValidationError marks a query the caller got wrong — an unknown
// dimension or metric, a value outside its allowed set, too many of
// something. The handlers answer it with 400; every other error out of the
// store is a failure of the query itself and stays a 500.
type QueryValidationError struct {
	msg string
}

func (e *QueryValidationError) Error() string { return e.msg }

func invalidf(format string, args ...any) error {
	return &QueryValidationError{msg: fmt.Sprintf(format, args...)}
}

// IsQueryValidationError reports whether err is the caller's mistake.
func IsQueryValidationError(err error) bool {
	var e *QueryValidationError
	return errors.As(err, &e)
}

// QueryTimeoutError is returned when a query ran out of its time budget.
// Only on-the-fly aggregation, which reads the raw usage table, takes long
// enough to hit it.
type QueryTimeoutError struct{}

func (*QueryTimeoutError) Error() string {
	return "query timed out: narrow the time range and try again"
}

// IsQueryTimeout reports whether err is a query that ran out of time.
func IsQueryTimeout(err error) bool {
	var e *QueryTimeoutError
	return errors.As(err, &e)
}

// ---------------------------------------------------------------------------
// Query sources
//
// A query reads one row set, always shaped the same: org_id, the dimension
// columns it groups or filters by, status_group, the bucket as bkt and the
// base measures of measureColumns. Metrics are computed over it, filtered,
// named and bucketed identically whichever table it came from.
// ---------------------------------------------------------------------------

// OnTheFlySource builds that row set from usage_logs for a query no
// pre-aggregation level covers: the hourly aggregation's SELECT for the given
// DataLens dimensions, with two placeholders for the window's start and end.
// The aggregator service provides it
// (service.DataLensAggregatorService.OnTheFly) so the measure expressions are
// defined once.
type OnTheFlySource func(dims []string) (sql string, err error)

// SetOnTheFlySource wires the usage_logs source for queries no level covers.
func (s *PgMetricsStore) SetOnTheFlySource(src OnTheFlySource) { s.onTheFly = src }

// OnTheFlyMaxDays bounds the window an on-the-fly query may read: every
// preset the API offers fits (last_90d is the widest), and a raw-table scan
// is refused beyond it instead of timing out.
const OnTheFlyMaxDays = 90

// DailyFoldLookbackDays is how many complete days — whole days in the
// database session's time zone — the daily fold re-aggregates each cycle
// (service.aggregateDaily). Day-granularity queries
// read the last this many days plus today from the hourly table, so they
// never depend on whether the fold has run for a day yet.
const DailyFoldLookbackDays = 3

// onTheFlyOnlyDimensions exist in usage_logs but in no pre-aggregation
// level: a query that groups or filters by one of them is always answered on
// the fly.
var onTheFlyOnlyDimensions = map[string]bool{"route": true, "error_type": true, "agent": true}

// QueryableDimensions lists the dimensions a query may group or filter by,
// sorted (queryableDimensions for callers outside the repository).
func QueryableDimensions() []string {
	dims := make([]string, 0, len(queryableDimensions))
	for dim := range queryableDimensions {
		dims = append(dims, dim)
	}
	sort.Strings(dims)
	return dims
}

// measureColumns are the base measures every metric in metricDefinitions is
// computed from. A source exposes all of them; TestMeasureColumns_CoverEveryMetric
// keeps the list in step with the metric expressions.
var measureColumns = []string{
	"request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens",
	"cache_creation_tokens", "prompt_cache_input_tokens", "tiered_requests", "tool_requests",
	"total_cost", "total_billable_cost", "total_latency_ms", "latency_samples",
	"total_first_token_ms", "first_token_samples",
	"error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits",
}

// granularityOf is the bucket size of a query; unset means day, like the
// handlers' default.
func granularityOf(params QueryParams) string {
	if params.Granularity == "" {
		return "day"
	}
	return params.Granularity
}

// neededDimensions lists what a query groups or filters by, each once and in
// the order given (the same request shape makes the same SQL, which keeps the
// prepared-statement cache small). "time" is the bucket and "status" sits in
// every level, so neither needs a dimension column of its own.
func neededDimensions(dims []string, filters []Filter) []string {
	var out []string
	seen := map[string]bool{}
	add := func(d string) {
		if d == "time" || d == "status" || seen[d] {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, d := range dims {
		add(d)
	}
	for _, f := range filters {
		add(f.Dimension)
	}
	return out
}

func hasAny(dims []string, set map[string]bool) bool {
	for _, d := range dims {
		if set[d] {
			return true
		}
	}
	return false
}

// queryProjection is what a query selects — the time bucket, its dimensions
// and its metrics — with the columns to group by and the column metadata.
func queryProjection(params QueryParams, defs map[string]metricDef, timeExpr string) (selectCols, groupCols []string, columnMeta []ColumnMeta) {
	selectCols = append(selectCols, timeExpr+" AS time_bucket")
	groupCols = append(groupCols, timeExpr)
	columnMeta = append(columnMeta, ColumnMeta{Key: "time_bucket", Label: "Time", Type: "time"})

	// Filter out the "time" pseudo-dimension — it's already emitted as time_bucket above.
	for _, dim := range params.Dimensions {
		if dim == "time" {
			continue
		}
		col := dimensionColumnMap[dim]
		selectCols = append(selectCols, col)
		groupCols = append(groupCols, col)
		columnMeta = append(columnMeta, ColumnMeta{Key: dim, Label: dimLabel(dim), Type: "dimension"})
	}
	for _, m := range params.Metrics {
		def := defs[m]
		selectCols = append(selectCols, def.Expr+" AS "+m)
		columnMeta = append(columnMeta, ColumnMeta{Key: m, Label: def.Label, Type: "metric", Format: def.Format})
	}
	return selectCols, groupCols, columnMeta
}

// sourceColumns is the column list of a pre-aggregated source: org_id, the
// dimension columns the query groups or filters by, status_group (the
// "status" dimension and filter) and the measures.
func sourceColumns(params QueryParams) string {
	cols := []string{"org_id"}
	for _, d := range neededDimensions(params.Dimensions, params.Filters) {
		cols = append(cols, dimensionColumnMap[d])
	}
	cols = append(cols, "status_group")
	return strings.Join(append(cols, measureColumns...), ", ")
}

// preAggSource is the row set a query reads from one pre-aggregation level.
//
// Hour granularity reads the hourly rows as they are. Day and coarser
// granularities read the daily table — except the newest days, which it does
// not hold yet: the daily fold only covers complete days, so today has no row
// until it ends. Those days (the fold's look-back window plus today) are read
// from the hourly table and bucketed by day here with the same expression the
// fold uses, so a day comes from exactly one table and the current day is in
// every preset range.
//
// Both tables bucket their days in the database session's time zone (the
// configured statistics time zone). The seam between them is therefore drawn
// by that zone's day of the boundary — the database truncates the bound
// itself — never by comparing a DATE with a UTC instant, which is off by the
// zone's offset and would count the seam day twice or drop it.
//
// org_id 0 (super admin, no org context) is an unscoped global view.
func (s *PgMetricsStore) preAggSource(params QueryParams, aggLevel, gran string, from, to time.Time) (string, []any) {
	cols := sourceColumns(params)
	orgCond, orgArgs := "", []any(nil)
	if params.OrgID > 0 {
		orgCond = " AND org_id = ?"
		orgArgs = append(orgArgs, params.OrgID)
	}
	if gran == "hour" {
		sql := "SELECT hour_bucket AS bkt, " + cols + " FROM datalens_hourly_metrics" +
			" WHERE agg_level = ? AND hour_bucket >= ? AND hour_bucket < ?" + orgCond
		return sql, append([]any{aggLevel, from, to}, orgArgs...)
	}

	// Days in the session zone's day of lo up to the day before that of hi.
	daily := func(lo, hi time.Time) (string, []any) {
		sql := "SELECT day_bucket AS bkt, " + cols + " FROM datalens_daily_metrics" +
			" WHERE agg_level = ? AND day_bucket >= " + s.dayOfBound() +
			" AND day_bucket < " + s.dayOfBound() + orgCond
		return sql, append([]any{aggLevel, lo, hi}, orgArgs...)
	}
	// Hourly rows from the session zone's day of lo on. Such a day begins up
	// to a day away from lo (a UTC midnight), so the rows are read from a day
	// before it and the earlier ones are dropped by their day.
	hourly := func(lo, hi time.Time) (string, []any) {
		dayOf := s.d.DateTrunc("day", "hour_bucket")
		sql := "SELECT " + dayOf + " AS bkt, " + cols + " FROM datalens_hourly_metrics" +
			" WHERE agg_level = ? AND hour_bucket >= ? AND hour_bucket < ? AND " + dayOf +
			" >= " + s.dayOfBound() + orgCond
		return sql, append([]any{aggLevel, lo.Add(-24 * time.Hour), hi, lo}, orgArgs...)
	}

	tail := dailyTailStart(from)
	switch {
	case !to.After(tail):
		// The range ends where the tail begins: the daily table has all of it.
		return daily(from, to)
	case !tail.After(from):
		// The range starts inside the tail: the daily table has none of it.
		return hourly(from, to)
	}
	head, headArgs := daily(from, tail)
	tailSQL, tailArgs := hourly(tail, to)
	return head + " UNION ALL " + tailSQL, append(headArgs, tailArgs...)
}

// dayOfBound is the session time zone's day of a time bound, truncated by
// the database. PostgreSQL cannot type a bare parameter inside date_trunc
// ("function date_trunc(unknown, unknown) is not unique"), so it is cast
// there; SQLite's DATE reads the bound as it is.
func (s *PgMetricsStore) dayOfBound() string {
	if s.d.Name() == "sqlite" {
		return s.d.DateTrunc("day", "?")
	}
	return s.d.DateTrunc("day", "CAST(? AS TIMESTAMPTZ)")
}

// dailyTailStart is the first day a day-granularity query reads from the
// hourly table: the daily fold's look-back window back from today, or the
// range's own start when that is later.
func dailyTailStart(from time.Time) time.Time {
	now := time.Now().UTC()
	tail := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).
		AddDate(0, 0, -DailyFoldLookbackDays)
	if from.After(tail) {
		return from
	}
	return tail
}

// queryOnTheFly answers a query no pre-aggregation level covers by running
// the hourly aggregation's SELECT over usage_logs for the query's window and
// dimensions, then bucketing, filtering and naming the result exactly like a
// pre-aggregated one. start is when the query began (for meta.QueryTimeMs).
func (s *PgMetricsStore) queryOnTheFly(ctx context.Context, params QueryParams, rangeStart, rangeEnd, start time.Time) (*QueryResult, error) {
	if s.onTheFly == nil {
		return nil, fmt.Errorf("query needs on-the-fly aggregation, which this build does not provide")
	}
	// The cap is on the range as asked for; widening it to whole days below
	// may add a day on each end.
	if rangeEnd.Sub(rangeStart) > OnTheFlyMaxDays*24*time.Hour {
		return nil, invalidf("this query is aggregated from usage logs, which covers at most %d days: narrow the time range", OnTheFlyMaxDays)
	}
	defs := getMetricDefs()
	for _, m := range params.Metrics {
		if defs[m].NeedsComparison {
			return nil, invalidf("metric %q needs pre-aggregated data and is not available for this query", m)
		}
	}

	gran := granularityOf(params)
	if gran != "hour" {
		// Whole days like the pre-aggregated path, so a day's figures agree
		// whichever source answers.
		rangeStart, rangeEnd = alignDailyRange(rangeStart, rangeEnd)
	}
	srcSQL, err := s.onTheFly(neededDimensions(params.Dimensions, params.Filters))
	if err != nil {
		return nil, err
	}

	// org_id 0 is the unscoped global view; anything else reads one org.
	scope := ""
	if params.OrgID > 0 {
		scope = "org_id = ?"
	}
	whereSQL, whereArgs, err := whereClause(params, scope, params.OrgID)
	if err != nil {
		return nil, err
	}

	selectCols, groupCols, columnMeta := queryProjection(params, defs, s.d.DateTrunc(gran, "hour_bucket"))
	sql := fmt.Sprintf("SELECT %s FROM (%s) ot%s",
		strings.Join(selectCols, ", "),
		srcSQL,
		whereSQL,
	)
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql += orderByClause(params)
	if params.Limit > 0 {
		sql += fmt.Sprintf(" LIMIT %d", params.Limit)
	}

	// The source's window bounds come first: they sit inside the derived table
	// (the TimeGte/Lt expressions wrap the column; the bound argument must be
	// in the dialect's comparison form — BoundTimeText for the SQLite shape).
	rows, err := scanMaps(ctx, s.db, sql, append([]any{boundTimeArg(s.d, rangeStart), boundTimeArg(s.d, rangeEnd)}, whereArgs...), columnMeta)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &QueryTimeoutError{}
	}
	if err != nil {
		return nil, fmt.Errorf("execute on-the-fly query: %w", err)
	}

	// The query's own deadline may have passed by now; naming the rows is a
	// few short lookups on their own budget.
	nameCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.resolveDimensionNames(nameCtx, rows, params.Dimensions); err != nil {
		return nil, fmt.Errorf("resolve dimension names: %w", err)
	}

	return &QueryResult{
		Columns: columnMeta,
		Rows:    rows,
		Total:   len(rows),
		Meta: QueryMeta{
			QueryTimeMs: int(time.Since(start).Milliseconds()),
			DataSource:  "usage_logs",
			Currency:    settings.PlatformCurrency(),
			OnTheFly:    true,
		},
	}, nil
}

// whereClause is the WHERE of a query: a leading scope condition (extraCond,
// bound to extraArgs) and the dimension filters, over a source that carries
// every filtered column. It returns "" when there is nothing to filter.
func whereClause(params QueryParams, extraCond string, extraArgs ...any) (string, []any, error) {
	var conds []string
	var args []any
	if extraCond != "" {
		conds = append(conds, extraCond)
		args = append(args, extraArgs...)
	}
	for _, f := range params.Filters {
		cond, a, err := buildFilterCondition(dimensionColumnMap[f.Dimension], f)
		if err != nil {
			return "", nil, invalidf("filter %s: %s", f.Dimension, err)
		}
		if cond != "" {
			conds = append(conds, cond)
			args = append(args, a...)
		}
	}
	if len(conds) == 0 {
		return "", nil, nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args, nil
}

// orderByClause renders ORDER BY from validated sort fields (validateSortBy
// and validateQueryParams): the time bucket, a grouped dimension's column or
// a requested metric, ascending unless asked otherwise.
func orderByClause(params QueryParams) string {
	if params.SortBy == "" {
		return ""
	}
	col := params.SortBy
	if dim, ok := dimensionColumnMap[params.SortBy]; ok {
		col = dim
	}
	dir := "ASC"
	if strings.EqualFold(params.SortOrder, "desc") {
		dir = "DESC"
	}
	return fmt.Sprintf(" ORDER BY %s %s", col, dir)
}

// boundTimeArg renders a window bound in the dialect's comparison form:
// SQLite's TimeGte/Lt compare datetime()-normalized text, so the argument is
// the same normalized text; typed-timestamp dialects take the value raw.
func boundTimeArg(d dialect.Dialect, t time.Time) any {
	if d.Name() == "sqlite" {
		return dialecttest.BoundTimeText(t)
	}
	return t
}
