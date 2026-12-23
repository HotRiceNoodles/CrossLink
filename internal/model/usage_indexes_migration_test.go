package model

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// usageLogRedundantIndexes 是 000148 删掉的 6 个索引，以及接替它们的索引：
// 单列索引被复合索引的前缀覆盖，部分索引被同列的复合索引覆盖。
var usageLogRedundantIndexes = map[string]string{
	"idx_usage_logs_api_key_id":      "idx_usage_logs_api_key_created_at",
	"idx_usage_logs_org_id":          "idx_usage_logs_org_created",
	"idx_usage_logs_team_id":         "idx_usage_logs_team_created",
	"idx_usage_logs_model_requested": "idx_usage_logs_model_created",
	"idx_usage_logs_fallback":        "idx_usage_logs_fallback_created",
	"idx_usage_logs_currency":        "",
}

func usageLogIndexNames(t *testing.T, db *gorm.DB) map[string]bool {
	t.Helper()
	var names []string
	require.NoError(t, db.Raw("SELECT indexname FROM pg_indexes WHERE tablename = 'usage_logs'").Scan(&names).Error)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
	}
	return have
}

// 000148 必须在真实的迁移链上生效：冗余索引消失，接替它们的索引在场，回退干净。
// 不可 t.Parallel（dialecttest.PG / t.Chdir）。
func TestUsageRedundantIndexesMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 147)
	db := pg.DB

	have := usageLogIndexNames(t, db)
	for dropped := range usageLogRedundantIndexes {
		require.True(t, have[dropped], "%s exists before 000148", dropped)
	}

	require.NoError(t, m.Migrate(148), "000148 up must apply")
	have = usageLogIndexNames(t, db)
	for dropped, covering := range usageLogRedundantIndexes {
		require.False(t, have[dropped], "%s must be gone after 000148", dropped)
		if covering != "" {
			require.True(t, have[covering], "%s must still answer the queries %s answered", covering, dropped)
		}
	}

	require.NoError(t, m.Steps(-1), "000148 down must apply cleanly")
	have = usageLogIndexNames(t, db)
	for dropped := range usageLogRedundantIndexes {
		require.True(t, have[dropped], "%s must be back after the down step", dropped)
	}
}
