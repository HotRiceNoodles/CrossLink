package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/usagepart"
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
	rawLogsDays  int    // raw usage-log retention in days; 0 keeps the rows for good
	exportDir    string // where the rows of a month that is dropped are written first
	// startedAt and retentionWarmup keep the raw-log retention out of the
	// first warmup after a start (see enforceRawLogsRetention).
	startedAt       time.Time
	retentionWarmup time.Duration
	// fullFoldFor is the day boundary (aggregateDaily's dayEnd) for which the
	// full daily window was last folded; guarded by mu. See aggregateDaily.
	fullFoldFor time.Time
	// retentionWarned guards the one-shot warnings about a raw-log retention
	// that is set but cannot act.
	retentionWarned atomic.Bool
	// settings, when wired (SetRetentionProvider), supplies the retention
	// day counts per cleanup cycle (hot-reload via PUT /system/config).
	// nil ⇒ boot values. The interval/lookback/backfill remain boot-pinned.
	settings DataLensSettingsProvider
	// scheduledRunLock, when set (SetScheduledRunLock), lets one replica in
	// the fleet run each SCHEDULED cycle; nil ⇒ every replica runs its own,
	// as a single-instance deployment does. An on-demand refresh
	// (AggregateOnce) is an administrator's explicit act and is not locked.
	scheduledRunLock func(ctx context.Context) (release func(), ok bool)
}

// SetScheduledRunLock makes the scheduled cycles single-run across the
// fleet (service.RedisRunLock); an on-demand refresh is not affected.
func (s *DataLensAggregatorService) SetScheduledRunLock(lock func(ctx context.Context) (release func(), ok bool)) {
	s.scheduledRunLock = lock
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

// effRawLogsDays returns the configured raw-log retention in day counts: 0
// keeps the raw usage_logs rows for good.
func (s *DataLensAggregatorService) effRawLogsDays() int {
	if s.settings != nil {
		return s.settings.DataLens().Retention.RawLogsDays
	}
	return s.rawLogsDays
}

// effExportDir is where the rows of a dropped month are written first.
func (s *DataLensAggregatorService) effExportDir() string {
	if s.settings != nil {
		return s.settings.DataLens().Retention.ExportDir
	}
	return s.exportDir
}

// retentionWarnSwap flips the one-shot warn flag, returning true exactly
// once per process.
func (s *DataLensAggregatorService) retentionWarnSwap(_ bool) bool {
	return s.retentionWarned.CompareAndSwap(false, true)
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
		db:              db,
		d:               d,
		levels:          DefaultLevels(),
		interval:        interval,
		lookback:        lookback,
		backfillDays:    cfg.Agg.BackfillDays,
		hourlyDays:      cfg.Retention.HourlyDays,
		dailyDays:       cfg.Retention.DailyDays,
		rawLogsDays:     cfg.Retention.RawLogsDays,
		exportDir:       cfg.Retention.ExportDir,
		startedAt:       time.Now(),
		retentionWarmup: max(interval, rawLogsRetentionWarmup),
	}
}

// rawLogsRetentionWarmup is how long after a start the raw usage logs are
// left alone even when their retention is set, and longer with a longer
// aggregation interval.
const rawLogsRetentionWarmup = 15 * time.Minute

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
			if s.scheduledRunLock != nil {
				// One cycle per interval across the fleet: the lock is held for
				// the interval (its TTL, see RedisRunLock), so a replica ticking
				// later in the same interval skips instead of running its own.
				release, ok := s.scheduledRunLock(ctx)
				if !ok {
					continue
				}
				s.mu.Lock()
				err := s.runAggregationCycle(ctx) // logged inside; a cycle's failure never stops the loop
				s.mu.Unlock()
				if err != nil {
					release() // nothing was computed: let another replica retry at its tick
				}
				continue
			}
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

// dimInfo maps a usage_logs dimension column to the column name the
// pre-agg tables store it under (insertCol) and the expression it is grouped
// by (groupCol, the raw column or the stand-in for the user dimension).
type dimInfo struct {
	insertCol string // e.g. "model_name"
	groupCol  string // e.g. "model_requested" (raw column for GROUP BY)
}

// usageUserExpr is the user a usage row is filed under: the row's own user_id, or — for rows
// written before the column existed — the key's current holder. It is the stand-in the usage
// list, the user_id filter and GET /usage/attribution apply (internal/admin/usage.go), so the
// by_user level agrees with them instead of filing every pre-upgrade row under "no user".
const usageUserExpr = "COALESCE(user_id, (SELECT k.created_by_id FROM api_keys k WHERE k.id = usage_logs.api_key_id))"

// dimSourceExpr is the expression a dimension is read from in usage_logs: the user dimension
// goes through the key-holder stand-in, the others are the plain columns.
func dimSourceExpr(dim string) string {
	if dim == "user_id" {
		return usageUserExpr
	}
	return dim
}

// dimMapping maps a usage_logs dimension column to its SELECT expression and
// the column name the pre-agg tables store it under. The entries after
// cost_center_id are source-only: usage_logs has the columns, no level
// writes them, and OnTheFly reads them for a query that asks for them.
var dimMapping = map[string]dimInfo{
	"model_requested": {insertCol: "model_name", groupCol: "model_requested"},
	"team_id":         {insertCol: "team_id", groupCol: "team_id"},
	"api_key_id":      {insertCol: "api_key_id", groupCol: "api_key_id"},
	"provider_id":     {insertCol: "provider_id", groupCol: "provider_id"},
	"user_id":         {insertCol: "user_id", groupCol: usageUserExpr},
	"project_id":      {insertCol: "project_id", groupCol: "project_id"},
	"cost_center_id":  {insertCol: "cost_center_id", groupCol: "cost_center_id"},
	"route_type":      {insertCol: "route_type", groupCol: "route_type"},
	"error_type":      {insertCol: "error_type", groupCol: "error_type"},
	"agent_type":      {insertCol: "agent_type", groupCol: "agent_type"},
}

// queryDimColumns names the usage_logs column behind each DataLens query
// dimension (the names a caller groups and filters by). The column the
// result is read back as is repository.dimensionColumnMap;
// TestQueryDimensions_AgreeWithRepository pins the two together.
var queryDimColumns = map[string]string{
	"model":       "model_requested",
	"team":        "team_id",
	"key":         "api_key_id",
	"provider":    "provider_id",
	"user":        "user_id",
	"project":     "project_id",
	"cost_center": "cost_center_id",
	"route":       "route_type",
	"error_type":  "error_type",
	"agent":       "agent_type",
}

// hourlyColumn is one column of the hourly aggregation: the name it is
// stored under and the expression it is computed with.
type hourlyColumn struct{ col, expr string }

// hourlyColumns is the row the hourly aggregation produces per (org,
// dimensions, status group, hour): the given dimensions, the status group,
// the hour and the measures. The aggregator INSERTs it into
// datalens_hourly_metrics (buildHourlySQL) and OnTheFly runs the same SELECT
// for a query no level covers — every measure is defined exactly here, once.
//
// The second return is the GROUP BY that goes with it, org_id first.
func (s *DataLensAggregatorService) hourlyColumns(dims []string) ([]hourlyColumn, []string, error) {
	var cols []hourlyColumn
	groupBy := []string{"org_id"}
	for _, dim := range dims {
		info, ok := dimMapping[dim]
		if !ok {
			return nil, nil, fmt.Errorf("dimension column %q is not mapped in usage_logs", dim)
		}
		cols = append(cols, hourlyColumn{col: info.insertCol, expr: info.groupCol})
		groupBy = append(groupBy, info.groupCol)
	}

	hourTrunc := s.d.DateTrunc("hour", "created_at")
	cols = append(cols,
		hourlyColumn{"status_group", statusGroupCASE()},
		hourlyColumn{"hour_bucket", hourTrunc},

		hourlyColumn{"request_count", "COUNT(*)"},
		hourlyColumn{"input_tokens", "SUM(input_tokens)"},
		hourlyColumn{"output_tokens", "SUM(output_tokens)"},
		hourlyColumn{"reasoning_tokens", "SUM(reasoning_tokens)"},
		hourlyColumn{"cache_read_tokens", "SUM(cache_read_tokens)"},
		// Billing observability (批次二 + KV-cache P2).
		hourlyColumn{"cache_creation_tokens", "SUM(cache_creation_tokens)"},
		hourlyColumn{"prompt_cache_input_tokens", s.d.ConditionalSumCol("input_tokens", "NOT cache_hit")},
		hourlyColumn{"tiered_requests", s.d.ConditionalSum("service_tier != ''")},
		hourlyColumn{"tool_requests", s.d.ConditionalSum("tools_used IS NOT NULL")},
		hourlyColumn{"total_cost", "SUM(cost)"},
		hourlyColumn{"total_billable_cost", "SUM(CASE WHEN billable_cost > 0 THEN billable_cost ELSE cost END)"},
		hourlyColumn{"total_latency_ms", "SUM(latency_ms)"},
		hourlyColumn{"min_latency_ms", "MIN(latency_ms)"},
		hourlyColumn{"max_latency_ms", "MAX(latency_ms)"},
		hourlyColumn{"latency_samples", "COUNT(*)"},
		hourlyColumn{"total_first_token_ms", "SUM(COALESCE(first_token_ms, 0))"},
		hourlyColumn{"first_token_samples", "COUNT(first_token_ms)"},
		hourlyColumn{"error_count", s.d.ConditionalSum("status_code >= 400")},
		hourlyColumn{"fallback_count", s.d.ConditionalSum("fallback_count > 0")},
		hourlyColumn{"retry_count", s.d.ConditionalSum("retry_count > 0")},
		hourlyColumn{"guardrail_blocks", s.d.ConditionalSum("guardrail_triggered")},
		hourlyColumn{"cache_hits", s.d.ConditionalSum("cache_hit")},
		hourlyColumn{"distinct_sessions", "COUNT(DISTINCT CASE WHEN session_id != '' THEN session_id END)"},
		hourlyColumn{"distinct_keys", "COUNT(DISTINCT api_key_id)"},
		hourlyColumn{"latency_bucket_50", s.d.ConditionalSum("latency_ms BETWEEN 0 AND 49")},
		hourlyColumn{"latency_bucket_100", s.d.ConditionalSum("latency_ms BETWEEN 50 AND 99")},
		hourlyColumn{"latency_bucket_200", s.d.ConditionalSum("latency_ms BETWEEN 100 AND 199")},
		hourlyColumn{"latency_bucket_500", s.d.ConditionalSum("latency_ms BETWEEN 200 AND 499")},
		hourlyColumn{"latency_bucket_1000", s.d.ConditionalSum("latency_ms BETWEEN 500 AND 999")},
		hourlyColumn{"latency_bucket_2000", s.d.ConditionalSum("latency_ms BETWEEN 1000 AND 1999")},
		hourlyColumn{"latency_bucket_5000", s.d.ConditionalSum("latency_ms BETWEEN 2000 AND 4999")},
		hourlyColumn{"latency_bucket_slow", s.d.ConditionalSum("latency_ms >= 5000")},
		hourlyColumn{"ctx_system_tokens", s.d.ConditionalSumCol("system_tokens", ctxAnalyzedCond)},
		hourlyColumn{"ctx_history_tokens", s.d.ConditionalSumCol("history_tokens", ctxAnalyzedCond)},
		hourlyColumn{"ctx_question_tokens", s.d.ConditionalSumCol("question_tokens", ctxAnalyzedCond)},
		hourlyColumn{"ctx_tool_tokens", s.d.ConditionalSumCol("tool_tokens", ctxAnalyzedCond)},
		hourlyColumn{"ctx_tool_output_tokens", s.d.ConditionalSumCol("tool_output_tokens", ctxAnalyzedCond)},
		hourlyColumn{"ctx_total_window", s.d.ConditionalSumCol("context_window", ctxAnalyzedCond)},
		hourlyColumn{"ctx_analyzed_count", s.d.ConditionalCountWhere(ctxAnalyzedCond)},
		hourlyColumn{"ctx_overflow_count", s.d.ConditionalSum(ctxAnalyzedCond + " AND (analysis_flags & 1) != 0")},
		hourlyColumn{"ctx_window_unknown_count", s.d.ConditionalSum(ctxAnalyzedCond + " AND (analysis_flags & 8) != 0")},
		hourlyColumn{"ctx_util_bucket_lt50", s.d.ConditionalSum(ctxAnalyzedCond + " AND context_utilization_bp >= 0 AND context_utilization_bp < 5000")},
		hourlyColumn{"ctx_util_bucket_50_80", s.d.ConditionalSum(ctxAnalyzedCond + " AND context_utilization_bp >= 5000 AND context_utilization_bp < 8000")},
		hourlyColumn{"ctx_util_bucket_80_95", s.d.ConditionalSum(ctxAnalyzedCond + " AND context_utilization_bp >= 8000 AND context_utilization_bp < 9500")},
		hourlyColumn{"ctx_util_bucket_gt95", s.d.ConditionalSum(ctxAnalyzedCond + " AND context_utilization_bp >= 9500")},
	)
	groupBy = append(groupBy, statusGroupCASE(), hourTrunc)
	return cols, groupBy, nil
}

// hourlySelect is the SELECT behind the hourly aggregation for one dimension
// set: what usage_logs adds up to per (org, dimensions, status group, hour),
// over a window bound by two placeholders (start, end). With a level name the
// rows carry agg_level, as the INSERT into datalens_hourly_metrics needs
// (buildHourlySQL); without one the row set is what OnTheFly hands a query.
func (s *DataLensAggregatorService) hourlySelect(level string, dims []string) (string, error) {
	cols, groupBy, err := s.hourlyColumns(dims)
	if err != nil {
		return "", err
	}
	names := []string{"org_id"}
	selects := []string{"org_id"}
	if level != "" {
		names = append(names, "agg_level")
		selects = append(selects, fmt.Sprintf("'%s' AS agg_level", level))
	}
	for _, c := range cols {
		names = append(names, c.col)
		selects = append(selects, c.expr+" AS "+c.col)
	}
	sql := fmt.Sprintf("SELECT %s\nFROM usage_logs\nWHERE created_at >= ? AND created_at < ? AND org_id IS NOT NULL\nGROUP BY %s",
		strings.Join(selects, ", "), strings.Join(groupBy, ", "))
	if level == "" {
		return sql, nil
	}
	return "INSERT INTO datalens_hourly_metrics (" + strings.Join(names, ", ") + ")\n" + sql, nil
}

// buildHourlySQL is the hourly window replacement of one level: its INSERT
// ... SELECT over usage_logs, bound to [start, end).
func (s *DataLensAggregatorService) buildHourlySQL(level AggregateLevel, start, end time.Time) (string, []any, error) {
	sql, err := s.hourlySelect(level.Name, level.Dimensions)
	if err != nil {
		return "", nil, fmt.Errorf("level %s: %w", level.Name, err)
	}
	return sql, []any{start, end}, nil
}

// OnTheFly is the usage_logs source of repository.PgMetricsStore
// (repository.OnTheFlySource): the hourly aggregation's SELECT for the given
// DataLens dimensions, with two placeholders for the window's start and end.
// Only the requested dimensions are grouped by, so a query no pre-aggregation
// level covers — project × user, a team-scoped caller filtering by team, a
// drill-down path — is answered from the same measures the levels hold.
func (s *DataLensAggregatorService) OnTheFly(dims []string) (string, error) {
	cols := make([]string, 0, len(dims))
	for _, d := range dims {
		col, ok := queryDimColumns[d]
		if !ok {
			return "", fmt.Errorf("dimension %q has no column in usage_logs", d)
		}
		cols = append(cols, col)
	}
	return s.hourlySelect("", cols)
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
				sql, args, err := s.buildHourlySQL(level, start, now)
				if err != nil {
					return 0, err
				}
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
// delete+insert semantics. sqlite carries no expression unique index on
// these tables, so no upsert target exists there; the delete+insert form
// works identically on all dialects. One caveat: unlike PG's upsert (whose
// expression unique index made concurrent cycles converge), two aggregator
// processes racing on a dialect without that unique key could in principle
// duplicate window rows — single-node deployments (the norm) are unaffected,
// and PG keeps its unique index as the backstop.
// The transaction runs without the pool's statement cap: over a large usage
// table one INSERT ... SELECT is legitimately long.
func (s *DataLensAggregatorService) replaceWindow(ctx context.Context, level string, delSQL string, delArgs []any, insert func(tx *gorm.DB) (int64, error)) (int64, error) {
	var rows int64
	err := dialect.WithoutStatementTimeout(ctx, s.db, func(tx *gorm.DB) error {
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
// sides canonical. PostgreSQL compares server-side against typed values — the
// raw bound is exact there, and gran "" forces it (needed when the window
// edge deliberately falls INSIDE a bucket, e.g. "now" as the rolling-hourly
// upper bound so the in-progress bucket stays in scope).
func (s *DataLensAggregatorService) bucketBound(col, op, gran string) string {
	if gran != "" && s.d.Name() == "sqlite" {
		return fmt.Sprintf("%s %s %s", col, op, s.d.DateTrunc(gran, "?"))
	}
	return fmt.Sprintf("%s %s ?", col, op)
}

// dayOfBound is the session time zone's day of a bound, cut by the database
// itself — the cut the daily rows are bucketed by. PostgreSQL cannot type a
// bare parameter inside date_trunc, so it is cast there; SQLite's DATE reads
// the bound as it is.
func (s *DataLensAggregatorService) dayOfBound() string {
	if s.d.Name() == "sqlite" {
		return s.d.DateTrunc("day", "?")
	}
	return s.d.DateTrunc("day", "CAST(? AS TIMESTAMPTZ)")
}

// dayWindow selects the rows of a timestamp column whose day — in the session
// time zone, the day the daily tables are bucketed by — is at least the day
// of dayStart and before the day of dayEnd. A day is always taken whole. The
// window's bounds are instants (UTC midnights): cutting the rows at them
// leaves the day at each edge with only the hours inside the window, and it
// stays that way once the day has left the window. The first comparison is a
// plain instant one, a day early, so the column's index still narrows the
// scan; the day comparisons make the exact cut.
func (s *DataLensAggregatorService) dayWindow(col string, dayStart, dayEnd time.Time) (string, []any) {
	dayOf := s.d.DateTrunc("day", col)
	sql := s.bucketBound(col, ">=", "day") + " AND " +
		dayOf + " >= " + s.dayOfBound() + " AND " +
		dayOf + " < " + s.dayOfBound()
	return sql, []any{dayStart.Add(-24 * time.Hour), dayStart, dayEnd}
}

// windowDelete clears the daily rows a replace is about to rewrite: the days
// of the window in the session time zone, from the day of dayStart up to the
// day before that of dayEnd — the days dayWindow selects from the sources, so
// each of them is cleared before it is inserted again, whole or not at all.
func (s *DataLensAggregatorService) windowDelete(table string, dayStart, dayEnd time.Time) (string, []any) {
	return "DELETE FROM " + table + " WHERE day_bucket >= " + s.dayOfBound() +
		" AND day_bucket < " + s.dayOfBound(), []any{dayStart, dayEnd}
}

// aggregateDaily runs the two-step daily aggregation over the complete days
// the cycle re-folds.
//
// Which days those are. A day's hourly rows stop changing once the hourly
// aggregation's look-back no longer reaches them — with the default
// three-hour look-back that is every day but yesterday. The full look-back
// window (repository.DailyFoldLookbackDays days,
// the window day-granularity queries read from the hourly table instead, so
// the two must agree on its length) is folded once per day — the first cycle
// after the day turned, and the first after a start — which keeps the
// self-heal a missed run needs. Every other cycle folds yesterday alone.
// A look-back longer than a day leaves one more day still changing: the
// next full fold catches it up, and day-granularity queries read that day
// from the hourly table meanwhile.
//
// The two steps cover the same days on purpose. The fold writes the distinct
// columns as zero (they cannot be summed from hourly rows), and the second
// step reads them back from the raw usage logs — ten scans per day, the
// expensive half of the cycle. Folding a final day without recomputing its
// distinct counts would leave them at zero.
func (s *DataLensAggregatorService) aggregateDaily(ctx context.Context) error {
	now := time.Now().UTC()
	dayEnd := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	fullWindow := !s.fullFoldFor.Equal(dayEnd)
	days := 1
	if fullWindow {
		days = repository.DailyFoldLookbackDays
	}
	dayStart := dayEnd.Add(-time.Duration(days) * 24 * time.Hour)

	// Step 1: Aggregate from hourly_metrics to daily_metrics (SUM/MIN/MAX).
	if err := s.aggregateDailyFromHourly(ctx, dayStart, dayEnd); err != nil {
		return fmt.Errorf("daily from hourly: %w", err)
	}

	// Step 2: distinct_sessions and distinct_keys from raw usage_logs per level.
	if err := s.updateDailyDistinctCounts(ctx, dayStart, dayEnd); err != nil {
		return fmt.Errorf("daily distinct counts: %w", err)
	}
	// A failed round leaves fullFoldFor where it was: the full window is
	// retried by every cycle until one succeeds.
	s.fullFoldFor = dayEnd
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
	// The dimension columns are spelled out here and in the INSERT and GROUP BY
	// lists below: a column added to the tables has to join all three.
	dimensionCols := []string{"team_id", "api_key_id", "provider_id", "user_id", "project_id", "cost_center_id",
		"model_name", "route_type", "status_group"}
	var selectExprs []string
	selectExprs = append(selectExprs, "org_id", "agg_level")
	selectExprs = append(selectExprs, dimensionCols...)
	selectExprs = append(selectExprs, dayTrunc+" AS day_bucket")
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
	insertCols := []string{"org_id", "agg_level"}
	insertCols = append(insertCols, dimensionCols...)
	insertCols = append(insertCols, "day_bucket")
	insertCols = append(insertCols, sumCols...)
	insertCols = append(insertCols, "min_latency_ms", "max_latency_ms", "distinct_sessions", "distinct_keys")

	// GROUP BY
	groupBy := []string{"org_id", "agg_level"}
	groupBy = append(groupBy, dimensionCols...)
	groupBy = append(groupBy, dayTrunc)

	// Whole days of the session time zone, see dayWindow.
	where, args := s.dayWindow("hour_bucket", dayStart, dayEnd)
	sql := fmt.Sprintf(
		"INSERT INTO datalens_daily_metrics (%s)\nSELECT %s\nFROM datalens_hourly_metrics\nWHERE %s\nGROUP BY %s",
		strings.Join(insertCols, ", "),
		strings.Join(selectExprs, ",\n"),
		where,
		strings.Join(groupBy, ", "),
	)

	t0 := time.Now()
	// One statement covers every agg_level (GROUP BY includes agg_level), so
	// the delete clears the window for all levels at once.
	delSQL, delArgs := s.windowDelete("datalens_daily_metrics", dayStart, dayEnd)
	rows, err := s.replaceWindow(ctx, "", delSQL, delArgs,
		func(tx *gorm.DB) (int64, error) {
			result := tx.Exec(sql, args...)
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

	var firstErr error
	// UPDATE ... FROM (sub) ... WHERE. SQLite takes no alias on the UPDATE
	// target and SET columns must be bare, so the target is spelled by its
	// full table name throughout.
	const tq = "datalens_daily_metrics"
	for _, level := range s.levels {
		t0 := time.Now()

		var selectCols []string
		var groupByCols []string
		var joinConds []string

		selectCols = append(selectCols, "sub.org_id")
		groupByCols = append(groupByCols, "sub.org_id")
		joinConds = append(joinConds, tq+".org_id = sub.org_id")

		for _, dim := range level.Dimensions {
			col := dimMapping[dim].insertCol
			selectCols = append(selectCols, "sub."+col)
			groupByCols = append(groupByCols, "sub."+col)
			// NULL is the unassigned bucket — the requests with no owner of this
			// kind. "=" never matches it, so both sides are folded onto a
			// sentinel first, the same ones the tables' unique indexes use.
			joinConds = append(joinConds, nullSafeEq(tq+"."+col, "sub."+col, col))
		}

		groupByCols = append(groupByCols, "sub.day_bucket", "sub.status_group")
		joinConds = append(joinConds,
			tq+".day_bucket = sub.day_bucket",

			tq+".status_group = sub.status_group",
			fmt.Sprintf("%s.agg_level = '%s'", tq, level.Name),
		)

		// Whole days of the session time zone, see dayWindow.
		whereClause, args := s.dayWindow("created_at", dayStart, dayEnd)
		whereClause += " AND org_id IS NOT NULL"

		// Build the subquery SELECT with the column names of the daily table. The user
		// dimension is read through the key-holder stand-in, like the hourly and daily rows it
		// is matched against.
		var subSelectParts []string
		subSelectParts = append(subSelectParts, "org_id")
		for _, dim := range level.Dimensions {
			subSelectParts = append(subSelectParts, dimSourceExpr(dim)+" AS "+dimMapping[dim].insertCol)
		}
		subSelectParts = append(subSelectParts,
			dayTrunc+" AS day_bucket",

			statusGroupCASE()+" AS status_group",
			"COUNT(DISTINCT CASE WHEN session_id != '' THEN session_id END) AS sessions",
			"COUNT(DISTINCT api_key_id) AS key_count",
		)

		// Build GROUP BY for subquery with proper column references.
		var subGroupBy []string
		subGroupBy = append(subGroupBy, "org_id")
		for _, dim := range level.Dimensions {
			subGroupBy = append(subGroupBy, dimSourceExpr(dim))
		}
		subGroupBy = append(subGroupBy, dayTrunc, statusGroupCASE())

		sql := fmt.Sprintf(
			"UPDATE datalens_daily_metrics\nSET distinct_sessions = sub.sessions, distinct_keys = sub.key_count\nFROM (\n  SELECT %s\n  FROM usage_logs\n  WHERE %s\n  GROUP BY %s\n) sub\nWHERE %s",
			strings.Join(subSelectParts, ", "),
			whereClause,
			strings.Join(subGroupBy, ", "),
			strings.Join(joinConds, " AND "),
		)

		// One statement over several days of raw rows: it may legitimately
		// run long, so it is not subject to the pool's statement cap.
		var rows int64
		execErr := dialect.WithoutStatementTimeout(ctx, s.db, func(tx *gorm.DB) error {
			result := tx.Exec(sql, args...)
			if result.RowsAffected >= 0 {
				rows = result.RowsAffected
			}
			return result.Error
		})
		elapsed := time.Since(t0)
		if execErr != nil {
			slog.Warn("datalens aggregator: daily distinct counts failed",
				"level", level.Name, "error", execErr, "elapsed_ms", elapsed.Milliseconds())
			s.updateAggStatus(ctx, level.Name, "daily_distinct", int(elapsed.Milliseconds()), int(rows), execErr)
			if firstErr == nil {
				firstErr = fmt.Errorf("daily distinct %s: %w", level.Name, execErr)
			}
			continue
		}
		s.updateAggStatus(ctx, level.Name, "daily_distinct", int(elapsed.Milliseconds()), int(rows), nil)
	}
	return firstErr
}

// aggregateToolDaily rolls up per-tool daily counters (M3b DataLens tool
// dimension). Both sources are folded into one INSERT..SELECT via UNION ALL
// so a (org, day, key, tool) row written by either source is written exactly
// once per cycle — two separate statements would zero each other's columns.
// Idempotent whole-window replacement (replaceWindow), same 3-day self-heal
// window as aggregateDaily.
//
// Unlike the usage fold, the window takes today's partial day as well: a
// day-granularity usage query reads the current day from the hourly table
// (repository.preAggSource), and the tool rollup has no hourly table — a
// call made today would stay invisible until tomorrow. The partial day is
// rewritten on every cycle and comes out whole the next day, while it is
// still inside the look-back.
func (s *DataLensAggregatorService) aggregateToolDaily(ctx context.Context) error {
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	const toolLookbackDays = 3
	dayStart := today.Add(-toolLookbackDays * 24 * time.Hour)
	// A bound a day ahead falls in tomorrow in whatever session time zone the
	// days are cut in, and dayWindow selects the days before the day of its
	// end bound — today included.
	dayEnd := now.Add(24 * time.Hour)

	sql, args := s.buildToolDailySQL(dayStart, dayEnd)
	t0 := time.Now()
	delSQL, delArgs := s.windowDelete("datalens_tool_daily_metrics", dayStart, dayEnd)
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
// api_key_id 0 (config-auth MCP traffic) normalizes to NULL. Each source
// reads whole days of the session time zone (dayWindow) and binds its own
// window: dayStart a day early, dayStart, dayEnd.
func (s *DataLensAggregatorService) buildToolDailySQL(start, end time.Time) (string, []any) {
	mcpDay := s.d.DateTrunc("day", "l.created_at")
	evDay := s.d.DateTrunc("day", "e.created_at")
	mcpWindow, mcpArgs := s.dayWindow("l.created_at", start, end)
	evWindow, evArgs := s.dayWindow("e.created_at", start, end)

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
			"    'mcp/' || l.server_name || '/' || l.tool_name AS tool_name,\n"+
			"    COUNT(*) AS mcp_calls,\n"+
			"    %s AS mcp_errors,\n"+
			"    %s AS mcp_blocked,\n"+
			"    %s AS total_duration_ms,\n"+
			"    %s AS duration_samples,\n"+
			"    0 AS first_seen_count, 0 AS definition_changed_count, 0 AS disappeared_count\n"+
			"  FROM mcp_tool_call_logs l\n"+
			"  WHERE "+mcpWindow+" AND l.method = 'tools/call' AND l.org_id IS NOT NULL\n"+
			"  GROUP BY l.org_id, %s, NULLIF(l.api_key_id, 0), l.server_name, l.tool_name\n"+
			"  UNION ALL\n"+
			"  SELECT e.org_id AS org_id, %s AS day_bucket, NULLIF(e.api_key_id, 0) AS api_key_id,\n"+
			"    e.tool_name AS tool_name,\n"+
			"    0 AS mcp_calls, 0 AS mcp_errors, 0 AS mcp_blocked, 0 AS total_duration_ms, 0 AS duration_samples,\n"+
			"    %s AS first_seen_count,\n"+
			"    %s AS definition_changed_count,\n"+
			"    %s AS disappeared_count\n"+
			"  FROM agent_toolset_events e\n"+
			"  WHERE "+evWindow+" AND e.org_id IS NOT NULL\n"+
			"  GROUP BY e.org_id, %s, NULLIF(e.api_key_id, 0), e.tool_name\n"+
			") src\n"+
			"GROUP BY org_id, day_bucket, api_key_id, tool_name",
		strings.Join(insertCols, ", "),
		mcpDay,
		s.d.ConditionalSum("l.status = 0"),
		s.d.ConditionalSum("l.status = -1"),
		s.d.ConditionalSumCol("l.duration", "l.status = 1"),
		s.d.ConditionalSum("l.status = 1"),
		mcpDay,
		evDay,
		s.d.ConditionalSum("e.event_type = 'first_seen'"),
		s.d.ConditionalSum("e.event_type = 'definition_changed'"),
		s.d.ConditionalSum("e.event_type = 'disappeared'"),
		evDay,
	)
	// No shared placeholders between the sources: each brings its own.
	return sql, append(mcpArgs, evArgs...)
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
					sql, args, err := s.buildHourlySQL(level, dayStart, dayEnd)
					if err != nil {
						return 0, err
					}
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
		delSQL, delArgs := s.windowDelete("datalens_tool_daily_metrics", dayStart, dayEnd)
		if _, err := s.replaceWindow(ctx, "tool", delSQL, delArgs,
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

// enforceRawLogsRetention applies raw_logs_days: every month partition of
// usage_logs that lies entirely past the retention is exported, checked and
// dropped. A retention that cannot act — below the minimum, no export
// directory, or a usage_logs that is not partitioned by month — is said once
// per process and is not an error: nothing was lost, and there is nothing
// the next cycle could do differently. So is the first warmup after a start,
// in which nothing is dropped at all.
func (s *DataLensAggregatorService) enforceRawLogsRetention(ctx context.Context, days int) error {
	// Not right after a start. An upgrade compares usage_logs' row count with
	// the one taken just before the new process started; a month whose
	// retention fell due in those minutes would show up there as rows lost.
	// A later cycle drops it.
	if time.Since(s.startedAt) < s.retentionWarmup {
		return nil
	}
	if days < usagepart.MinRetentionDays {
		if s.retentionWarnSwap(true) {
			slog.Warn("datalens retention: raw_logs_days is set but below the minimum; raw usage logs are kept",
				"raw_logs_days", days, "minimum", usagepart.MinRetentionDays)
		}
		return nil
	}
	if s.d == nil || s.d.PartitionSupport() != dialect.PartitionNative {
		return nil
	}
	_, err := usagepart.EnforceRetention(ctx, s.db, time.Now(), days, s.effExportDir())
	if errors.Is(err, usagepart.ErrNotPartitioned) || errors.Is(err, usagepart.ErrExportDir) {
		if s.retentionWarnSwap(true) {
			slog.Warn("datalens retention: raw_logs_days is set but no raw usage log is dropped", "raw_logs_days", days, "error", err)
		}
		return nil
	}
	return err
}

// cleanupRetentionPolicy removes stale pre-aggregated rows beyond the configured retention.
func (s *DataLensAggregatorService) cleanupRetentionPolicy(ctx context.Context) error {
	var firstErr error
	hourlyDays, dailyDays := s.effRetention()
	// Raw usage logs are kept for good unless a retention is set (U-14). Set,
	// it acts on a usage_logs that is partitioned by month only: every month
	// that lies entirely past the retention is exported, checked, then
	// dropped (internal/usagepart).
	if raw := s.effRawLogsDays(); raw > 0 {
		if err := s.enforceRawLogsRetention(ctx, raw); err != nil {
			slog.Warn("datalens aggregator: raw usage-log retention failed", "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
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

// nullSafeEq compares a dimension column of two row sets so that NULL
// matches NULL. The sentinel is the one the pre-agg tables' unique indexes
// fold the column onto: the empty string for the model name, -1 for every id.
func nullSafeEq(a, b, col string) string {
	sentinel := "-1"
	if col == "model_name" {
		sentinel = "''"
	}
	return fmt.Sprintf("COALESCE(%s, %s) = COALESCE(%s, %s)", a, sentinel, b, sentinel)
}

// ctxAnalyzedCond is the shared WHERE condition for context-analysis aggregation:
// exclude cache hits and rows that were never analyzed (analysis_flags IS NULL).
const ctxAnalyzedCond = "NOT cache_hit AND analysis_flags IS NOT NULL"
