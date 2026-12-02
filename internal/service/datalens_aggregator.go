package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DataLensAggregatorService runs background aggregation from usage_logs into
// pre-aggregated hourly and daily metric tables.
type DataLensAggregatorService struct {
	db           *gorm.DB
	d            dialect.Dialect
	levels       []AggregateLevel
	mu           sync.Mutex
	interval     time.Duration
	lookback     time.Duration
	backfillDays int
	hourlyDays   int
	dailyDays    int
	rawLogsDays  int // informational only (U-14): raw usage_logs are never deleted
	// rawLogsWarned guards the one-shot U-14 honesty warning per process.
	rawLogsWarned atomic.Bool
	// settings, when wired (SetRetentionProvider), supplies the retention
	// day counts per cleanup cycle (hot-reload via PUT /system/config).
	// nil ⇒ boot values. The interval/lookback/backfill remain boot-pinned.
	settings DataLensSettingsProvider
}

// DataLensSettingsProvider supplies effective DataLens settings per cycle
// (satisfied by *settings.Provider).
type DataLensSettingsProvider interface {
	DataLens() config.DataLensConfig
}

// SetSettingsProvider wires the runtime settings source (optional).
func (s *DataLensAggregatorService) SetSettingsProvider(p DataLensSettingsProvider) {
	s.settings = p
}

// effRetention returns the effective retention day counts.
func (s *DataLensAggregatorService) effRetention() (hourly, daily int) {
	if s.settings != nil {
		r := s.settings.DataLens().Retention
		return r.HourlyDays, r.DailyDays
	}
	return s.hourlyDays, s.dailyDays
}

// effRawLogsDays returns the configured raw-log retention day count. It is
// informational only (U-14): no code path deletes raw usage_logs.
func (s *DataLensAggregatorService) effRawLogsDays() int {
	if s.settings != nil {
		return s.settings.DataLens().Retention.RawLogsDays
	}
	return s.rawLogsDays
}

// rawLogsWarnSwap flips the one-shot warn flag, returning true exactly once
// per process for the U-14 honesty log.
func (s *DataLensAggregatorService) rawLogsWarnSwap(_ bool) bool {
	return s.rawLogsWarned.CompareAndSwap(false, true)
}

func NewDataLensAggregatorService(db *gorm.DB, d dialect.Dialect, cfg config.DataLensConfig) *DataLensAggregatorService {
	interval, _ := time.ParseDuration(cfg.Agg.Interval)
	lookback, _ := time.ParseDuration(cfg.Agg.Lookback)
	if interval == 0 {
		interval = time.Hour
	}
	if lookback == 0 {
		lookback = 3 * time.Hour
	}
	return &DataLensAggregatorService{
		db:           db,
		d:            d,
		levels:       DefaultLevels(),
		interval:     interval,
		lookback:     lookback,
		backfillDays: cfg.Agg.BackfillDays,
		hourlyDays:   cfg.Retention.HourlyDays,
		dailyDays:    cfg.Retention.DailyDays,
		rawLogsDays:  cfg.Retention.RawLogsDays,
	}
}

// Run starts the background aggregation loop. Blocks until ctx is cancelled.
func (s *DataLensAggregatorService) Run(ctx context.Context) {
	// Under the same lock as a cycle: an on-demand refresh (AggregateOnce)
	// overlapping the startup backfill would run two window replaces at once.
	s.mu.Lock()
	s.backfill(ctx)
	s.mu.Unlock()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			s.runAggregationCycle(ctx)
			s.mu.Unlock()
		}
	}
}

// AggregateOnce runs one aggregation cycle on demand.
func (s *DataLensAggregatorService) AggregateOnce(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runAggregationCycle(ctx)
}

// runAggregationCycle executes hourly, daily, then cleanup. Logs errors but continues.
func (s *DataLensAggregatorService) runAggregationCycle(ctx context.Context) error {
	var firstErr error
	if err := s.aggregateHourly(ctx); err != nil {
		slog.Warn("datalens aggregator: hourly failed", "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	if err := s.aggregateDaily(ctx); err != nil {
		slog.Warn("datalens aggregator: daily failed", "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	if err := s.aggregateToolDaily(ctx); err != nil {
		slog.Warn("datalens aggregator: tool daily failed", "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	if err := s.cleanupRetentionPolicy(ctx); err != nil {
		slog.Warn("datalens aggregator: cleanup failed", "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// dimInfo maps a usage_logs dimension column to its SELECT alias and INSERT column name.
type dimInfo struct {
	selectExpr string // e.g. "model_requested AS model_name"
	insertCol  string // e.g. "model_name"
	groupCol   string // e.g. "model_requested" (raw column for GROUP BY)
}

var dimMapping = map[string]dimInfo{
	"model_requested": {selectExpr: "model_requested AS model_name", insertCol: "model_name", groupCol: "model_requested"},
	"team_id":         {selectExpr: "team_id", insertCol: "team_id", groupCol: "team_id"},
	"api_key_id":      {selectExpr: "api_key_id", insertCol: "api_key_id", groupCol: "api_key_id"},
	"provider_id":     {selectExpr: "provider_id", insertCol: "provider_id", groupCol: "provider_id"},
}

// aggregateHourly runs the hourly window replacement for all levels.
func (s *DataLensAggregatorService) aggregateHourly(ctx context.Context) error {
	now := time.Now().UTC()
	// Hour-align the start: the insert groups rows by date_trunc('hour', ·),
	// so its oldest bucket is the bucket CONTAINING start — truncating start
	// (a) makes that bucket recomputed from its full hour of data, and
	// (b) makes the delete below cover every bucket the insert produces
	// (otherwise the boundary bucket survives the delete and the insert hits
	// PG's expression unique index).
	start := now.Add(-s.lookback).Truncate(time.Hour)

	// Upper bound stays raw "now" (bucketBound gran ""): the in-progress
	// bucket must stay in scope even though it only holds partial-hour data.
	delSQL := "DELETE FROM datalens_hourly_metrics WHERE agg_level = ? AND " +
		s.bucketBound("hour_bucket", ">=", "hour") + " AND " +
		s.bucketBound("hour_bucket", "<", "")

	var firstErr error
	for _, level := range s.levels {
		t0 := time.Now()
		rows, err := s.replaceWindow(ctx, level.Name,
			delSQL,
			[]any{level.Name, start, now},
			func(tx *gorm.DB) (int64, error) {
				sql, args := s.buildHourlySQL(level, start, now)
				result := tx.Exec(sql, args...)
				return result.RowsAffected, result.Error
			})
		elapsed := time.Since(t0)
		if err != nil {
			slog.Warn("datalens aggregator: hourly level failed",
				"level", level.Name, "error", err, "elapsed_ms", elapsed.Milliseconds())
			s.updateAggStatus(ctx, level.Name, "hourly", int(elapsed.Milliseconds()), int(rows), err)
			if firstErr == nil {
				firstErr = fmt.Errorf("hourly %s: %w", level.Name, err)
			}
			continue
		}
		slog.Info("datalens aggregator: hourly level done",
			"level", level.Name, "rows", rows, "elapsed_ms", elapsed.Milliseconds())
		s.updateAggStatus(ctx, level.Name, "hourly", int(elapsed.Milliseconds()), int(rows), nil)
	}
	return firstErr
}

// replaceWindow atomically refreshes one aggregation window: DELETE the
// window's pre-agg rows, then INSERT the recomputed set, in a single
// transaction. This is the portable replacement for the old PG-only
// INSERT ... ON CONFLICT (expression targets) DO UPDATE SET col = EXCLUDED.col
// — which was whole-row overwrite of the recomputed window, i.e. exactly
// delete+insert semantics. mysql/sqlite carry no expression unique index on
// these tables, so no upsert target exists there; the delete+insert form
// works identically on all dialects. One caveat: unlike PG's upsert (whose
// expression unique index made concurrent cycles converge), two aggregator
// processes racing on MySQL (no unique key) could in principle duplicate
// window rows — single-node deployments (the norm) are unaffected, and PG
// keeps its unique index as the backstop.
func (s *DataLensAggregatorService) replaceWindow(ctx context.Context, level string, delSQL string, delArgs []any, insert func(tx *gorm.DB) (int64, error)) (int64, error) {
	var rows int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(delSQL, delArgs...).Error; err != nil {
			return err
		}
		n, err := insert(tx)
		rows = n
		return err
	})
	return rows, err
}

// bucketBound renders "<col> <op> ?" for comparing a truncated bucket column
// against a driver-bound time. SQLite stores buckets as TEXT written by the
// trunc expression ('2026-11-02 14:00:00', no zone) while driver-bound times
// carry a zone suffix ('2026-11-02 14:00:00+00:00'); a direct text comparison
// between the two forms flips at exact bucket boundaries (string-prefix
// rules), so the bound goes through the same trunc expression to keep both
// sides canonical. PG/MySQL compare server-side against typed values — the
// raw bound is exact there, and gran "" forces it (needed when the window
// edge deliberately falls INSIDE a bucket, e.g. "now" as the rolling-hourly
// upper bound so the in-progress bucket stays in scope).
func (s *DataLensAggregatorService) bucketBound(col, op, gran string) string {
	if gran != "" && s.d.Name() == "sqlite" {
		return fmt.Sprintf("%s %s %s", col, op, s.d.DateTrunc(gran, "?"))
	}
	return fmt.Sprintf("%s %s ?", col, op)
}

// dayKeySource names one table a daily replace reads: the column it buckets
// by and the filter selecting the window's rows in it. The filter binds the
// window's start and end.
type dayKeySource struct {
	table, col, where string
}

// windowDelete clears the daily rows a replace is about to rewrite: the
// window's own day range — its bounds are UTC midnights — plus every day its
// sources bucket into. The two differ on PostgreSQL under a non-UTC session
// zone: date_trunc('day', ts) follows the zone while the range follows UTC,
// so the hours at the window's edge land on the neighbouring local day. Rows
// left standing there made the insert fail on the unique index (idx_ddm_upsert,
// idx_dtdm_upsert) for the rest of that local day.
func (s *DataLensAggregatorService) windowDelete(table string, dayStart, dayEnd time.Time, sources ...dayKeySource) (string, []any) {
	sql := "DELETE FROM " + table + " WHERE (" +
		s.bucketBound("day_bucket", ">=", "day") + " AND " +
		s.bucketBound("day_bucket", "<", "day") + ")"
	args := []any{dayStart, dayEnd}
	keySets := make([]string, 0, len(sources))
	for _, src := range sources {
		keySets = append(keySets, "SELECT DISTINCT "+s.d.DateTrunc("day", src.col)+" FROM "+src.table+" WHERE "+src.where)
		args = append(args, dayStart, dayEnd)
	}
	if len(keySets) > 0 {
		sql += " OR day_bucket IN (" + strings.Join(keySets, " UNION ") + ")"
	}
	return sql, args
}

func (s *DataLensAggregatorService) buildHourlySQL(level AggregateLevel, start, end time.Time) (string, []any) {
	hourTrunc := s.d.DateTrunc("hour", "created_at")

	// Build dimension-related SELECT / INSERT / GROUP BY fragments.
	var dimSelects, dimInserts, dimGroups []string
	for _, dim := range level.Dimensions {
		info, ok := dimMapping[dim]
		if !ok {
			continue
		}
		dimSelects = append(dimSelects, info.selectExpr)
		dimInserts = append(dimInserts, info.insertCol)
		dimGroups = append(dimGroups, info.groupCol)
	}

	// INSERT column list
	insertCols := []string{
		"org_id", "agg_level",
	}
	insertCols = append(insertCols, dimInserts...)
	insertCols = append(insertCols,
		"status_group", "hour_bucket",
		"request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens",
		"cache_creation_tokens", "prompt_cache_input_tokens", "tiered_requests", "tool_requests",
		"total_cost", "total_billable_cost", "total_latency_ms", "min_latency_ms", "max_latency_ms", "latency_samples",
		"total_first_token_ms", "first_token_samples",
		"error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits",
		"distinct_sessions", "distinct_keys",
		"latency_bucket_50", "latency_bucket_100", "latency_bucket_200",
		"latency_bucket_500", "latency_bucket_1000", "latency_bucket_2000",
		"latency_bucket_5000", "latency_bucket_slow",
		"ctx_system_tokens", "ctx_history_tokens", "ctx_question_tokens", "ctx_tool_tokens",
		"ctx_tool_output_tokens", "ctx_total_window",
		"ctx_analyzed_count", "ctx_overflow_count", "ctx_window_unknown_count",
		"ctx_util_bucket_lt50", "ctx_util_bucket_50_80", "ctx_util_bucket_80_95", "ctx_util_bucket_gt95",
	)

	// SELECT expressions
	selectExprs := []string{
		"org_id",
		fmt.Sprintf("'%s' AS agg_level", level.Name),
	}
	selectExprs = append(selectExprs, dimSelects...)
	selectExprs = append(selectExprs,
		statusGroupCASE(),
		hourTrunc+" AS hour_bucket",

		"COUNT(*) AS request_count",
		"SUM(input_tokens) AS input_tokens",
		"SUM(output_tokens) AS output_tokens",
		"SUM(reasoning_tokens) AS reasoning_tokens",
		"SUM(cache_read_tokens) AS cache_read_tokens",
		// Billing observability (批次二 + KV-cache P2).
		"SUM(cache_creation_tokens) AS cache_creation_tokens",
		s.d.ConditionalSumCol("input_tokens", "NOT cache_hit")+" AS prompt_cache_input_tokens",
		s.d.ConditionalSum("service_tier != ''")+" AS tiered_requests",
		s.d.ConditionalSum("tools_used IS NOT NULL")+" AS tool_requests",
		"SUM(cost) AS total_cost",
		"SUM(CASE WHEN billable_cost > 0 THEN billable_cost ELSE cost END) AS total_billable_cost",
		"SUM(latency_ms) AS total_latency_ms",
		"MIN(latency_ms) AS min_latency_ms",
		"MAX(latency_ms) AS max_latency_ms",
		"COUNT(*) AS latency_samples",
		"SUM(COALESCE(first_token_ms, 0)) AS total_first_token_ms",
		"COUNT(first_token_ms) AS first_token_samples",
		s.d.ConditionalSum("status_code >= 400")+" AS error_count",
		s.d.ConditionalSum("fallback_count > 0")+" AS fallback_count",
		s.d.ConditionalSum("retry_count > 0")+" AS retry_count",
		s.d.ConditionalSum("guardrail_triggered")+" AS guardrail_blocks",
		s.d.ConditionalSum("cache_hit")+" AS cache_hits",
		"COUNT(DISTINCT CASE WHEN session_id != '' THEN session_id END) AS distinct_sessions",
		"COUNT(DISTINCT api_key_id) AS distinct_keys",
		s.d.ConditionalSum("latency_ms BETWEEN 0 AND 49")+" AS latency_bucket_50",
		s.d.ConditionalSum("latency_ms BETWEEN 50 AND 99")+" AS latency_bucket_100",
		s.d.ConditionalSum("latency_ms BETWEEN 100 AND 199")+" AS latency_bucket_200",
		s.d.ConditionalSum("latency_ms BETWEEN 200 AND 499")+" AS latency_bucket_500",
		s.d.ConditionalSum("latency_ms BETWEEN 500 AND 999")+" AS latency_bucket_1000",
		s.d.ConditionalSum("latency_ms BETWEEN 1000 AND 1999")+" AS latency_bucket_2000",
		s.d.ConditionalSum("latency_ms BETWEEN 2000 AND 4999")+" AS latency_bucket_5000",
		s.d.ConditionalSum("latency_ms >= 5000")+" AS latency_bucket_slow",
		s.d.ConditionalSumCol("system_tokens", ctxAnalyzedCond)+" AS ctx_system_tokens",
		s.d.ConditionalSumCol("history_tokens", ctxAnalyzedCond)+" AS ctx_history_tokens",
		s.d.ConditionalSumCol("question_tokens", ctxAnalyzedCond)+" AS ctx_question_tokens",
		s.d.ConditionalSumCol("tool_tokens", ctxAnalyzedCond)+" AS ctx_tool_tokens",
		s.d.ConditionalSumCol("tool_output_tokens", ctxAnalyzedCond)+" AS ctx_tool_output_tokens",
		s.d.ConditionalSumCol("context_window", ctxAnalyzedCond)+" AS ctx_total_window",
		s.d.ConditionalCountWhere(ctxAnalyzedCond)+" AS ctx_analyzed_count",
		s.d.ConditionalSum(ctxAnalyzedCond+" AND (analysis_flags & 1) != 0")+" AS ctx_overflow_count",
		s.d.ConditionalSum(ctxAnalyzedCond+" AND (analysis_flags & 8) != 0")+" AS ctx_window_unknown_count",
		s.d.ConditionalSum(ctxAnalyzedCond+" AND context_utilization_bp >= 0 AND context_utilization_bp < 5000")+" AS ctx_util_bucket_lt50",
		s.d.ConditionalSum(ctxAnalyzedCond+" AND context_utilization_bp >= 5000 AND context_utilization_bp < 8000")+" AS ctx_util_bucket_50_80",
		s.d.ConditionalSum(ctxAnalyzedCond+" AND context_utilization_bp >= 8000 AND context_utilization_bp < 9500")+" AS ctx_util_bucket_80_95",
		s.d.ConditionalSum(ctxAnalyzedCond+" AND context_utilization_bp >= 9500")+" AS ctx_util_bucket_gt95",
	)

	// GROUP BY columns
	groupBy := []string{"org_id"}
	groupBy = append(groupBy, dimGroups...)
	groupBy = append(groupBy, statusGroupCASE(), hourTrunc)

	sql := fmt.Sprintf(
		"INSERT INTO datalens_hourly_metrics (%s)\nSELECT %s\nFROM usage_logs\nWHERE created_at >= ? AND created_at < ? AND org_id IS NOT NULL\nGROUP BY %s",
		strings.Join(insertCols, ", "),
		strings.Join(selectExprs, ",\n"),
		strings.Join(groupBy, ", "),
	)

	return sql, []any{start, end}
}

// aggregateDaily runs the two-step daily aggregation.
func (s *DataLensAggregatorService) aggregateDaily(ctx context.Context) error {
	now := time.Now().UTC()
	dayEnd := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	// Re-aggregate the last few complete days each cycle — aggregation is a
	// per-day UPSERT (idempotent), so a wider window self-heals a missed run
	// (process down across midnight, transient failure) instead of leaving a
	// permanent gap. Steady-state used to touch only yesterday.
	const dailyLookbackDays = 3
	dayStart := dayEnd.Add(-dailyLookbackDays * 24 * time.Hour)

	// Step 1: Aggregate from hourly_metrics to daily_metrics (SUM/MIN/MAX).
	if err := s.aggregateDailyFromHourly(ctx, dayStart, dayEnd); err != nil {
		return fmt.Errorf("daily from hourly: %w", err)
	}

	// Step 2: Update distinct_sessions and distinct_keys from raw usage_logs per level.
	if err := s.updateDailyDistinctCounts(ctx, dayStart, dayEnd); err != nil {
		return fmt.Errorf("daily distinct counts: %w", err)
	}
	return nil
}

func (s *DataLensAggregatorService) aggregateDailyFromHourly(ctx context.Context, dayStart, dayEnd time.Time) error {
	dayTrunc := s.d.DateTrunc("day", "hour_bucket")

	// Non-distinct metric columns: aggregated as SUM, except min/max.
	sumCols := []string{
		"request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens",
		"cache_creation_tokens", "prompt_cache_input_tokens", "tiered_requests", "tool_requests",
		"total_cost", "total_billable_cost", "total_latency_ms", "latency_samples",
		"total_first_token_ms", "first_token_samples",
		"error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits",
		"latency_bucket_50", "latency_bucket_100", "latency_bucket_200",
		"latency_bucket_500", "latency_bucket_1000", "latency_bucket_2000",
		"latency_bucket_5000", "latency_bucket_slow",
		"ctx_system_tokens", "ctx_history_tokens", "ctx_question_tokens", "ctx_tool_tokens",
		"ctx_tool_output_tokens", "ctx_total_window",
		"ctx_analyzed_count", "ctx_overflow_count", "ctx_window_unknown_count",
		"ctx_util_bucket_lt50", "ctx_util_bucket_50_80", "ctx_util_bucket_80_95", "ctx_util_bucket_gt95",
	}

	// Build SELECT: SUM for most, MIN for min_latency, MAX for max_latency, 0 for distinct.
	var selectExprs []string
	selectExprs = append(selectExprs,
		"org_id", "agg_level", "team_id", "api_key_id", "provider_id",
		"model_name", "route_type", "status_group",
		dayTrunc+" AS day_bucket",
	)
	for _, col := range sumCols {
		selectExprs = append(selectExprs, "SUM("+col+") AS "+col)
	}
	selectExprs = append(selectExprs,
		"MIN(min_latency_ms) AS min_latency_ms",
		"MAX(max_latency_ms) AS max_latency_ms",
		"0 AS distinct_sessions",
		"0 AS distinct_keys",
	)

	// INSERT column list: all dimension + metric columns.
	insertCols := []string{
		"org_id", "agg_level", "team_id", "api_key_id", "provider_id",
		"model_name", "route_type", "status_group", "day_bucket",
	}
	insertCols = append(insertCols, sumCols...)
	insertCols = append(insertCols, "min_latency_ms", "max_latency_ms", "distinct_sessions", "distinct_keys")

	// GROUP BY
	groupBy := []string{
		"org_id", "agg_level", "team_id", "api_key_id", "provider_id",
		"model_name", "route_type", "status_group",
		dayTrunc,
	}

	sql := fmt.Sprintf(
		"INSERT INTO datalens_daily_metrics (%s)\nSELECT %s\nFROM datalens_hourly_metrics\nWHERE %s AND %s\nGROUP BY %s",
		strings.Join(insertCols, ", "),
		strings.Join(selectExprs, ",\n"),
		s.bucketBound("hour_bucket", ">=", "day"),
		s.bucketBound("hour_bucket", "<", "day"),
		strings.Join(groupBy, ", "),
	)

	t0 := time.Now()
	// One statement covers every agg_level (GROUP BY includes agg_level), so
	// the delete clears the window for all levels at once.
	delSQL, delArgs := s.windowDelete("datalens_daily_metrics", dayStart, dayEnd,
		dayKeySource{"datalens_hourly_metrics", "hour_bucket", s.bucketBound("hour_bucket", ">=", "day") + " AND " + s.bucketBound("hour_bucket", "<", "day")})
	rows, err := s.replaceWindow(ctx, "", delSQL, delArgs,
		func(tx *gorm.DB) (int64, error) {
			result := tx.Exec(sql, dayStart, dayEnd)
			return result.RowsAffected, result.Error
		})
	elapsed := time.Since(t0)
	if err != nil {
		slog.Warn("datalens aggregator: daily from hourly failed", "error", err, "elapsed_ms", elapsed.Milliseconds())
		return err
	}
	slog.Info("datalens aggregator: daily from hourly done", "rows", rows, "elapsed_ms", elapsed.Milliseconds())
	return nil
}

// updateDailyDistinctCounts updates distinct_sessions and distinct_keys in daily_metrics
// by querying raw usage_logs per aggregation level.
func (s *DataLensAggregatorService) updateDailyDistinctCounts(ctx context.Context, dayStart, dayEnd time.Time) error {
	dayTrunc := s.d.DateTrunc("day", "created_at")

	// dimensionColumnMap maps dimension names used in AggregateLevel to usage_logs columns.
	dimensionColumnMap := map[string]string{
		"model_requested": "model_name", // in daily table, stored as model_name
		"team_id":         "team_id",
		"api_key_id":      "api_key_id",
		"provider_id":     "provider_id",
	}

	var firstErr error
	// MySQL family: UPDATE ... JOIN (sub) ON ... SET with the target aliased
	// "d". PG/SQLite: UPDATE ... FROM (sub) ... WHERE — SQLite takes no alias
	// on the UPDATE target and SET columns must be bare, so both spell the
	// target by full table name.
	isMySQL := false
	if n := s.d.Name(); n == "mysql" || n == "oceanbase" {
		isMySQL = true
	}
	tq := "datalens_daily_metrics"
	if isMySQL {
		tq = "d"
	}
	for _, level := range s.levels {
		t0 := time.Now()

		var selectCols []string
		var groupByCols []string
		var joinConds []string
		var whereExtras []string

		selectCols = append(selectCols, "sub.org_id")
		groupByCols = append(groupByCols, "sub.org_id")
		joinConds = append(joinConds, tq+".org_id = sub.org_id")

		for _, dim := range level.Dimensions {
			col := dimensionColumnMap[dim]
			if col == "" {
				continue
			}
			selectCols = append(selectCols, "sub."+col)
			groupByCols = append(groupByCols, "sub."+col)
			joinConds = append(joinConds, fmt.Sprintf("%s.%s = sub.%s", tq, col, col))
			whereExtras = append(whereExtras, dim+" IS NOT NULL")
		}

		groupByCols = append(groupByCols, "sub.day_bucket", "sub.status_group")
		joinConds = append(joinConds,
			tq+".day_bucket = sub.day_bucket",

			tq+".status_group = sub.status_group",
			fmt.Sprintf("%s.agg_level = '%s'", tq, level.Name),
		)

		whereClause := "created_at >= ? AND created_at < ? AND org_id IS NOT NULL"
		if len(whereExtras) > 0 {
			whereClause += " AND " + strings.Join(whereExtras, " AND ")
		}

		// For model_requested dim, we need to SELECT it as model_name alias to match the daily table column.
		// Build the subquery SELECT with proper aliasing.
		var subSelectParts []string
		subSelectParts = append(subSelectParts, "org_id")
		for _, dim := range level.Dimensions {
			col := dimensionColumnMap[dim]
			if dim == "model_requested" {
				subSelectParts = append(subSelectParts, "model_requested AS model_name")
			} else {
				subSelectParts = append(subSelectParts, col)
			}
		}
		subSelectParts = append(subSelectParts,
			dayTrunc+" AS day_bucket",

			statusGroupCASE()+" AS status_group",
			"COUNT(DISTINCT CASE WHEN session_id != '' THEN session_id END) AS sessions",
			// "keys" would collide with MySQL's KEYS keyword (1064 even after
			// AS / a dot), so the alias is key_count.
			"COUNT(DISTINCT api_key_id) AS key_count",
		)

		// Build GROUP BY for subquery with proper column references.
		var subGroupBy []string
		subGroupBy = append(subGroupBy, "org_id")
		for _, dim := range level.Dimensions {
			if dim == "model_requested" {
				subGroupBy = append(subGroupBy, "model_requested")
			} else {
				col := dimensionColumnMap[dim]
				subGroupBy = append(subGroupBy, col)
			}
		}
		subGroupBy = append(subGroupBy, dayTrunc, statusGroupCASE())

		var sql string
		if isMySQL {
			sql = fmt.Sprintf(
				"UPDATE datalens_daily_metrics d\nJOIN (\n  SELECT %s\n  FROM usage_logs\n  WHERE %s\n  GROUP BY %s\n) sub ON %s\nSET d.distinct_sessions = sub.sessions, d.distinct_keys = sub.key_count",
				strings.Join(subSelectParts, ", "),
				whereClause,
				strings.Join(subGroupBy, ", "),
				strings.Join(joinConds, " AND "),
			)
		} else {
			sql = fmt.Sprintf(
				"UPDATE datalens_daily_metrics\nSET distinct_sessions = sub.sessions, distinct_keys = sub.key_count\nFROM (\n  SELECT %s\n  FROM usage_logs\n  WHERE %s\n  GROUP BY %s\n) sub\nWHERE %s",
				strings.Join(subSelectParts, ", "),
				whereClause,
				strings.Join(subGroupBy, ", "),
				strings.Join(joinConds, " AND "),
			)
		}

		result := s.db.WithContext(ctx).Exec(sql, dayStart, dayEnd)
		elapsed := time.Since(t0)
		rows := 0
		if result.RowsAffected >= 0 {
			rows = int(result.RowsAffected)
		}
		if result.Error != nil {
			slog.Warn("datalens aggregator: daily distinct counts failed",
				"level", level.Name, "error", result.Error, "elapsed_ms", elapsed.Milliseconds())
			s.updateAggStatus(ctx, level.Name, "daily_distinct", int(elapsed.Milliseconds()), rows, result.Error)
			if firstErr == nil {
				firstErr = fmt.Errorf("daily distinct %s: %w", level.Name, result.Error)
			}
			continue
		}
		s.updateAggStatus(ctx, level.Name, "daily_distinct", int(elapsed.Milliseconds()), rows, nil)
	}
	return firstErr
}

// aggregateToolDaily rolls up per-tool daily counters (M3b DataLens tool
// dimension). Both sources are folded into one INSERT..SELECT via UNION ALL
// so a (org, day, key, tool) row written by either source is written exactly
// once per cycle — two separate statements would zero each other's columns.
// Idempotent whole-window replacement (replaceWindow), same 3-day self-heal
// window as aggregateDaily.
func (s *DataLensAggregatorService) aggregateToolDaily(ctx context.Context) error {
	now := time.Now().UTC()
	dayEnd := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	const toolLookbackDays = 3
	dayStart := dayEnd.Add(-toolLookbackDays * 24 * time.Hour)

	sql, args := s.buildToolDailySQL(dayStart, dayEnd)
	t0 := time.Now()
	// Same day keys buildToolDailySQL reads, with its own filters.
	delSQL, delArgs := s.windowDelete("datalens_tool_daily_metrics", dayStart, dayEnd,
		dayKeySource{"mcp_tool_call_logs l", "l.created_at", "l.created_at >= ? AND l.created_at < ? AND l.method = 'tools/call' AND l.org_id IS NOT NULL"},
		dayKeySource{"agent_toolset_events e", "e.created_at", "e.created_at >= ? AND e.created_at < ? AND e.org_id IS NOT NULL"})
	rows, err := s.replaceWindow(ctx, "tool", delSQL, delArgs,
		func(tx *gorm.DB) (int64, error) {
			result := tx.Exec(sql, args...)
			return result.RowsAffected, result.Error
		})
	elapsed := time.Since(t0)
	if err != nil {
		slog.Warn("datalens aggregator: tool daily failed", "error", err, "elapsed_ms", elapsed.Milliseconds())
		s.updateAggStatus(ctx, "tool", "daily", int(elapsed.Milliseconds()), int(rows), err)
		return err
	}
	slog.Info("datalens aggregator: tool daily done", "rows", rows, "elapsed_ms", elapsed.Milliseconds())
	s.updateAggStatus(ctx, "tool", "daily", int(elapsed.Milliseconds()), int(rows), nil)
	return nil
}

// buildToolDailySQL builds the tool rollup INSERT (the caller's
// replaceWindow deletes the window first — the old PG-only
// ON CONFLICT expression-target upsert is gone, see replaceWindow).
// Source 1: mcp_tool_call_logs (per-call truth; only tools/call counts as a
// tool call, tools/list is discovery traffic). Tool names get the mcp/
// {server}/{tool} prefix to match agent_toolset_profiles (M4 naming).
// Source 2: agent_toolset_events (first_seen / definition_changed history).
// api_key_id 0 (config-auth MCP traffic) normalizes to NULL.
func (s *DataLensAggregatorService) buildToolDailySQL(start, end time.Time) (string, []any) {
	mcpDay := s.d.DateTrunc("day", "l.created_at")
	evDay := s.d.DateTrunc("day", "e.created_at")

	insertCols := []string{
		"org_id", "day_bucket", "api_key_id", "tool_name",
		"mcp_calls", "mcp_errors", "mcp_blocked",
		"total_duration_ms", "duration_samples",
		"first_seen_count", "definition_changed_count", "disappeared_count",
	}

	sql := fmt.Sprintf(
		"INSERT INTO datalens_tool_daily_metrics (%s)\n"+
			"SELECT org_id, day_bucket, api_key_id, tool_name,\n"+
			"  SUM(mcp_calls) AS mcp_calls, SUM(mcp_errors) AS mcp_errors, SUM(mcp_blocked) AS mcp_blocked,\n"+
			"  SUM(total_duration_ms) AS total_duration_ms, SUM(duration_samples) AS duration_samples,\n"+
			"  SUM(first_seen_count) AS first_seen_count, SUM(definition_changed_count) AS definition_changed_count,\n"+
			"  SUM(disappeared_count) AS disappeared_count\n"+
			"FROM (\n"+
			"  SELECT l.org_id AS org_id, %s AS day_bucket, NULLIF(l.api_key_id, 0) AS api_key_id,\n"+
			"    %s AS tool_name,\n"+
			"    COUNT(*) AS mcp_calls,\n"+
			"    %s AS mcp_errors,\n"+
			"    %s AS mcp_blocked,\n"+
			"    %s AS total_duration_ms,\n"+
			"    %s AS duration_samples,\n"+
			"    0 AS first_seen_count, 0 AS definition_changed_count, 0 AS disappeared_count\n"+
			"  FROM mcp_tool_call_logs l\n"+
			"  WHERE l.created_at >= ? AND l.created_at < ? AND l.method = 'tools/call' AND l.org_id IS NOT NULL\n"+
			"  GROUP BY l.org_id, %s, NULLIF(l.api_key_id, 0), l.server_name, l.tool_name\n"+
			"  UNION ALL\n"+
			"  SELECT e.org_id AS org_id, %s AS day_bucket, NULLIF(e.api_key_id, 0) AS api_key_id,\n"+
			"    %s,\n"+ // eventToolExpr carries its own " AS tool_name"
			"    0 AS mcp_calls, 0 AS mcp_errors, 0 AS mcp_blocked, 0 AS total_duration_ms, 0 AS duration_samples,\n"+
			"    %s AS first_seen_count,\n"+
			"    %s AS definition_changed_count,\n"+
			"    %s AS disappeared_count\n"+
			"  FROM agent_toolset_events e\n"+
			"  WHERE e.created_at >= ? AND e.created_at < ? AND e.org_id IS NOT NULL\n"+
			"  GROUP BY e.org_id, %s, NULLIF(e.api_key_id, 0), e.tool_name\n"+
			") src\n"+
			"GROUP BY org_id, day_bucket, api_key_id, tool_name",
		strings.Join(insertCols, ", "),
		mcpDay,
		s.toolNameExpr("l.server_name", "l.tool_name"),
		s.d.ConditionalSum("l.status = 0"),
		s.d.ConditionalSum("l.status = -1"),
		s.d.ConditionalSumCol("l.duration", "l.status = 1"),
		s.d.ConditionalSum("l.status = 1"),
		mcpDay,
		evDay,
		s.eventToolExpr(),
		s.d.ConditionalSum("e.event_type = 'first_seen'"),
		s.d.ConditionalSum("e.event_type = 'definition_changed'"),
		s.d.ConditionalSum("e.event_type = 'disappeared'"),
		evDay,
	)
	// Each source binds its own window placeholders (no shared $1/$2).
	return sql, []any{start, end, start, end}
}

// toolNameExpr builds 'mcp/' + server + '/' + tool: `||` concatenation on
// PG-family/SQLite, CONCAT() on the MySQL family (`||` is logical OR there).
// The MySQL form is wrapped in CONVERT(... USING utf8mb4): the CONCAT result
// carries the connection-default collation while the event-source UNION arm
// carries the table collation — MySQL 8 rejects that mix (error 1271), and
// CONVERT resets both arms to the charset's default collation.
func (s *DataLensAggregatorService) toolNameExpr(serverCol, toolCol string) string {
	if n := s.d.Name(); n == "mysql" || n == "oceanbase" {
		return fmt.Sprintf("CONVERT(CONCAT('mcp/', %s, '/', %s) USING utf8mb4)", serverCol, toolCol)
	}
	return fmt.Sprintf("'mcp/' || %s || '/' || %s", serverCol, toolCol)
}

// eventToolExpr is the event-source arm of the tool rollup's UNION. Same
// CONVERT normalization as toolNameExpr on MySQL, so both arms agree on one
// collation (see toolNameExpr).
func (s *DataLensAggregatorService) eventToolExpr() string {
	if n := s.d.Name(); n == "mysql" || n == "oceanbase" {
		return "CONVERT(e.tool_name USING utf8mb4) AS tool_name"
	}
	return "e.tool_name AS tool_name"
}

// backfill aggregates historical data for the last backfillDays days.
func (s *DataLensAggregatorService) backfill(ctx context.Context) {
	if s.backfillDays <= 0 {
		return
	}
	now := time.Now().UTC()
	days := s.backfillDays
	slog.Info("datalens aggregator: starting backfill", "days", days)

	emptyStreak := 0
	for i := days; i >= 1; i-- {
		dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i)
		dayEnd := dayStart.AddDate(0, 0, 1)

		select {
		case <-ctx.Done():
			slog.Info("datalens aggregator: backfill cancelled")
			return
		default:
		}

		// Hourly aggregation for this day — track rows affected.
		totalRows := 0
		for _, level := range s.levels {
			rows, err := s.replaceWindow(ctx, level.Name,
				"DELETE FROM datalens_hourly_metrics WHERE agg_level = ? AND "+
					s.bucketBound("hour_bucket", ">=", "hour")+" AND "+
					s.bucketBound("hour_bucket", "<", "hour"),
				[]any{level.Name, dayStart, dayEnd},
				func(tx *gorm.DB) (int64, error) {
					sql, args := s.buildHourlySQL(level, dayStart, dayEnd)
					result := tx.Exec(sql, args...)
					return result.RowsAffected, result.Error
				})
			if err != nil {
				slog.Warn("datalens aggregator: backfill hourly failed",
					"level", level.Name, "day", dayStart.Format("2006-01-02"), "error", err)
			} else {
				totalRows += int(rows)
			}
		}

		// Daily aggregation for this day.
		if err := s.aggregateDailyFromHourly(ctx, dayStart, dayEnd); err != nil {
			slog.Warn("datalens aggregator: backfill daily failed",
				"day", dayStart.Format("2006-01-02"), "error", err)
		}
		// Tool rollup for this day (M3b).
		toolSQL, toolArgs := s.buildToolDailySQL(dayStart, dayEnd)
		if _, err := s.replaceWindow(ctx, "tool",
			"DELETE FROM datalens_tool_daily_metrics WHERE "+
				s.bucketBound("day_bucket", ">=", "day")+" AND "+
				s.bucketBound("day_bucket", "<", "day"),
			[]any{dayStart, dayEnd},
			func(tx *gorm.DB) (int64, error) {
				result := tx.Exec(toolSQL, toolArgs...)
				return result.RowsAffected, result.Error
			}); err != nil {
			slog.Warn("datalens aggregator: backfill tool daily failed",
				"day", dayStart.Format("2006-01-02"), "error", err)
		}
		if err := s.updateDailyDistinctCounts(ctx, dayStart, dayEnd); err != nil {
			slog.Warn("datalens aggregator: backfill daily distinct failed",
				"day", dayStart.Format("2006-01-02"), "error", err)
		}

		// Fast-forward through historical gaps with no data.
		if totalRows == 0 {
			emptyStreak++
			if emptyStreak >= 14 {
				slog.Info("datalens aggregator: backfill skipping remaining days (14 consecutive empty)",
					"last_checked", dayStart.Format("2006-01-02"), "remaining_days", i-1)
				break
			}
		} else {
			emptyStreak = 0
		}

		// Throttle between days to reduce DB I/O pressure.
		time.Sleep(2 * time.Second)
	}
	slog.Info("datalens aggregator: backfill complete", "days", days)
}

// cleanupRetentionPolicy removes stale pre-aggregated rows beyond the configured retention.
func (s *DataLensAggregatorService) cleanupRetentionPolicy(ctx context.Context) error {
	var firstErr error
	hourlyDays, dailyDays := s.effRetention()
	// U-14: raw_logs_days has no enforcement by design — usage_logs are the
	// financial audit trail (billing/reconciliation), and DataLens aggregates
	// are not billing-complete. Surface the truth once instead of letting
	// operators believe old raw logs are being pruned. Enabling deletion is a
	// pending product decision (partition DROP vs bounded batch delete).
	if raw := s.effRawLogsDays(); raw > 0 && s.rawLogsWarnSwap(true) {
		slog.Warn("datalens retention: raw_logs_days is configured but NOT enforced — raw usage_logs are never deleted (financial audit trail); see docs/deployment for the retention decision plan", "raw_logs_days", raw)
	}
	if hourlyDays > 0 {
		cutoff := time.Now().UTC().AddDate(0, 0, -hourlyDays)
		result := s.db.WithContext(ctx).Exec(
			"DELETE FROM datalens_hourly_metrics WHERE hour_bucket < ?", cutoff,
		)
		if result.Error != nil {
			slog.Warn("datalens aggregator: hourly cleanup failed", "error", result.Error)
			if firstErr == nil {
				firstErr = result.Error
			}
		} else if result.RowsAffected > 0 {
			slog.Info("datalens aggregator: hourly cleanup", "deleted", result.RowsAffected, "cutoff", cutoff.Format("2006-01-02"))
		}
	}
	if dailyDays > 0 {
		cutoff := time.Now().UTC().AddDate(0, 0, -dailyDays)
		result := s.db.WithContext(ctx).Exec(
			"DELETE FROM datalens_daily_metrics WHERE day_bucket < ?", cutoff,
		)
		if result.Error != nil {
			slog.Warn("datalens aggregator: daily cleanup failed", "error", result.Error)
			if firstErr == nil {
				firstErr = result.Error
			}
		} else if result.RowsAffected > 0 {
			slog.Info("datalens aggregator: daily cleanup", "deleted", result.RowsAffected, "cutoff", cutoff.Format("2006-01-02"))
		}
		// Tool rollup shares the daily retention window (M3b).
		result = s.db.WithContext(ctx).Exec(
			"DELETE FROM datalens_tool_daily_metrics WHERE day_bucket < ?", cutoff,
		)
		if result.Error != nil {
			slog.Warn("datalens aggregator: tool daily cleanup failed", "error", result.Error)
			if firstErr == nil {
				firstErr = result.Error
			}
		} else if result.RowsAffected > 0 {
			slog.Info("datalens aggregator: tool daily cleanup", "deleted", result.RowsAffected, "cutoff", cutoff.Format("2006-01-02"))
		}
	}
	return firstErr
}

// updateAggStatus upserts aggregation health status for a level/type pair.
func (s *DataLensAggregatorService) updateAggStatus(ctx context.Context, level, aggType string, durationMs int, rows int, err error) {
	status := model.DataLensAggStatus{
		AggLevel:       level,
		AggType:        aggType,
		LastSuccessAt:  time.Now().UTC(),
		LastDurationMs: durationMs,
		RowsAffected:   rows,
		UpdatedAt:      time.Now().UTC(),
	}
	if err != nil {
		msg := err.Error()
		status.ErrorMessage = &msg
	}

	upsertErr := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "agg_level"},
			{Name: "agg_type"},
		},
		DoUpdates: clause.AssignmentColumns([]string{
			"last_success_at", "last_duration_ms", "rows_affected",
			"error_message", "updated_at",
		}),
	}).Create(&status).Error
	if upsertErr != nil {
		slog.Warn("datalens aggregator: failed to update agg status",
			"level", level, "agg_type", aggType, "error", upsertErr)
	}
}

// statusGroupCASE returns the SQL CASE expression for mapping status_code to status_group.
func statusGroupCASE() string {
	return `CASE WHEN status_code >= 200 AND status_code < 300 THEN 200 WHEN status_code = 429 THEN 429 WHEN status_code >= 400 AND status_code < 500 THEN 400 WHEN status_code >= 500 THEN 500 ELSE 0 END`
}

// ctxAnalyzedCond is the shared WHERE condition for context-analysis aggregation:
// exclude cache hits and rows that were never analyzed (analysis_flags IS NULL).
const ctxAnalyzedCond = "NOT cache_hit AND analysis_flags IS NOT NULL"
