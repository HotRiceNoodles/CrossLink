package repository

import (
	"context"
	"strconv"
	"testing"
	"time"

	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// prompt_cache_hit_rate is cache_read_tokens / input_tokens — cache tokens are part of
// the input — the same denominator as the usage page's prompt-cache card.
func TestQuery_PromptCacheHitRate_IsReadTokensOverInputTokens(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialect.NewSQLiteDialect(dialect.DBConfig{}))

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	name := func(v string) *string { return &v }
	rows := []model.DataLensDailyMetric{
		{OrgID: 1, AggLevel: "by_model", ModelName: name("claude"), DayBucket: day, RequestCount: 2, InputTokens: 1800, CacheReadTokens: 600},
		{OrgID: 1, AggLevel: "by_model", ModelName: name("gpt"), DayBucket: day, RequestCount: 1, InputTokens: 1000, CacheReadTokens: 1000},
		// No cache traffic: 0, not a division by zero and not a NULL row.
		{OrgID: 1, AggLevel: "by_model", ModelName: name("plain"), DayBucket: day, RequestCount: 3, InputTokens: 500},
		// The other aggregation levels share the table; a by-model query must not sum them.
		{OrgID: 1, AggLevel: "global", DayBucket: day, RequestCount: 6, InputTokens: 999_999, CacheReadTokens: 999_999},
		// Another org's rows are invisible to org 1.
		{OrgID: 2, AggLevel: "by_model", ModelName: name("claude"), DayBucket: day, RequestCount: 9, InputTokens: 70_000, CacheReadTokens: 70_000},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"model"},
		Metrics:     []string{"prompt_cache_hit_rate", "input_tokens", "cache_read_tokens"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day",
		SortBy:      "model",
		SortOrder:   "asc",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 3)

	// Rows are keyed by SQL column names; the column meta carries the format hint.
	var rateMeta *ColumnMeta
	for i := range res.Columns {
		if res.Columns[i].Key == "prompt_cache_hit_rate" {
			rateMeta = &res.Columns[i]
		}
	}
	require.NotNil(t, rateMeta)
	assert.Equal(t, "Prompt Cache Hit Rate", rateMeta.Label)
	assert.Equal(t, "percent", rateMeta.Format)

	byModel := map[string]map[string]any{}
	for _, r := range res.Rows {
		byModel[r["model_name"].(string)] = r
	}
	assert.InDelta(t, 600.0/1800.0, metricFloat(t, byModel["claude"]["prompt_cache_hit_rate"]), 1e-9)
	assert.InDelta(t, 1.0, metricFloat(t, byModel["gpt"]["prompt_cache_hit_rate"]), 1e-9)
	assert.InDelta(t, 0.0, metricFloat(t, byModel["plain"]["prompt_cache_hit_rate"]), 1e-9)
	assert.EqualValues(t, 1800, byModel["claude"]["input_tokens"])
	assert.EqualValues(t, 600, byModel["claude"]["cache_read_tokens"])
}

// The gateway response cache (cache_hit_rate: hits / requests) and the upstream prompt
// cache (prompt_cache_hit_rate: read tokens / input tokens) are different numbers and
// must not be conflated: here every request is a response-cache hit but only part of
// the input was served from the prompt cache.
func TestQuery_PromptCacheHitRate_IsDistinctFromResponseCacheHitRate(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialect.NewSQLiteDialect(dialect.DBConfig{}))

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.Create(&model.DataLensDailyMetric{
		OrgID: 1, AggLevel: "global", DayBucket: day, RequestCount: 4, CacheHits: 4, InputTokens: 4000, CacheReadTokens: 1000,
	}).Error)

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"time"},
		Metrics:     []string{"prompt_cache_hit_rate", "cache_hit_rate"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)
	assert.InDelta(t, 0.25, metricFloat(t, res.Rows[0]["prompt_cache_hit_rate"]), 1e-9)
	assert.InDelta(t, 1.0, metricFloat(t, res.Rows[0]["cache_hit_rate"]), 1e-9)
}

func TestQuery_PromptCacheHitRate_ExcludesResponseCacheHitTokens(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.DataLensDailyMetric{}))
	s := NewPgMetricsStore(db, dialect.NewSQLiteDialect(dialect.DBConfig{}))

	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	// Total input_tokens = 5000 (2000 reached upstream + 3000 from response-cache HITs).
	// Upstream served 1000 tokens from prompt cache => true prompt_cache_hit_rate is 1000/2000 = 0.5,
	// NOT diluted to 1000/5000 = 0.2 by gateway HITs.
	require.NoError(t, db.Create(&model.DataLensDailyMetric{
		OrgID: 1, AggLevel: "global", DayBucket: day, RequestCount: 5, CacheHits: 3,
		InputTokens: 5000, PromptCacheInputTokens: 2000, CacheReadTokens: 1000,
	}).Error)

	res, err := s.Query(context.Background(), QueryParams{
		OrgID:       1,
		Dimensions:  []string{"time"},
		Metrics:     []string{"prompt_cache_hit_rate", "cache_hit_rate"},
		TimeRange:   TimeRange{Type: "absolute", Start: ptrTime(day), End: ptrTime(day.AddDate(0, 0, 1))},
		Granularity: "day",
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)
	assert.InDelta(t, 0.5, metricFloat(t, res.Rows[0]["prompt_cache_hit_rate"]), 1e-9)
	assert.InDelta(t, 0.6, metricFloat(t, res.Rows[0]["cache_hit_rate"]), 1e-9)
}

func metricFloat(t *testing.T, v any) float64 {
	t.Helper()
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case []byte:
		f, err := strconv.ParseFloat(string(x), 64)
		require.NoError(t, err)
		return f
	case string:
		f, err := strconv.ParseFloat(x, 64)
		require.NoError(t, err)
		return f
	}
	t.Fatalf("unexpected numeric type %T", v)
	return 0
}
