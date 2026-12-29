package model

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// pgAtVersion 在一次性 PostgreSQL 库上用真实迁移链迁到 version，返回可继续按步
// 进退的 migrator。不可 t.Parallel（dialecttest.PG / t.Chdir）。
func pgAtVersion(t *testing.T, version uint) (*dialecttest.PGDB, *migrate.Migrate) {
	t.Helper()
	pg := dialecttest.PG(t, dialecttest.NoMigrate())
	t.Chdir(filepath.Join("..", ".."))
	m, err := migrate.New("file://migrations/postgres", pg.URL())
	require.NoError(t, err)
	require.NoError(t, m.Migrate(version))
	t.Cleanup(func() { _, _ = m.Close() })
	return pg, m
}

// insertUsageLog writes a usage row carrying only the columns the real table
// requires (and any extras given), as a row written before the migration under
// test would have been.
func insertUsageLog(t *testing.T, db *gorm.DB, requestID, extraColumns, extraValues string) {
	t.Helper()
	sql := `INSERT INTO usage_logs (request_id, route_type, model_requested, model_used, status_code` +
		extraColumns + `) VALUES ('` + requestID + `', 'openai', 'm', 'm', 200` + extraValues + `)`
	require.NoError(t, db.Exec(sql).Error)
}

// Cache-fidelity acceptance: the 000111 migration must apply cleanly on the
// real pre-migration table and round-trip down.
func TestUsageCacheCreationMigration(t *testing.T) {
	// 105 是社区链上 111 之前的最后一个版本；合并树在 106–110 另有商业 overlay 的
	// 迁移，所以按目标版本号迁移，不按步数。
	pg, m := pgAtVersion(t, 105)
	db := pg.DB

	insertUsageLog(t, db, "r1", "", "")
	require.NoError(t, m.Migrate(111), "000111 up must apply on the pre-migration shape")

	var zero int64
	require.NoError(t, db.Raw(`SELECT cache_creation_tokens FROM usage_logs WHERE request_id='r1'`).Scan(&zero).Error)
	require.Zero(t, zero, "rows written before the migration read back the column default")

	require.NoError(t, m.Steps(-1), "000111 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("usage_logs", "cache_creation_tokens"))
}

// Prompt-cache price observability: the 000118 migration must apply cleanly on
// the pre-migration table, leave existing rows NULL (= "not recorded", never 0)
// and round-trip down.
func TestUsageCacheDiscountMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 117)
	db := pg.DB

	// A legacy row that predates the column.
	// A legacy row that predates the column.
	insertUsageLog(t, db, "legacy", ", cache_read_tokens", ", 500")
	require.NoError(t, m.Steps(1), "000118 up must apply on the pre-migration shape")

	// The legacy row reads back NULL, not a fabricated 0.
	var legacy struct {
		CacheDiscount *float64
	}
	require.NoError(t, db.Raw(`SELECT cache_discount FROM usage_logs WHERE request_id='legacy'`).Scan(&legacy).Error)
	require.Nil(t, legacy.CacheDiscount, "rows written before the migration must stay NULL (not recorded)")

	// A new row stores the signed value with the precision the UI relies on.
	insertUsageLog(t, db, "new", ", cache_discount", ", -0.01234567")
	var fresh struct {
		CacheDiscount *float64
	}
	require.NoError(t, db.Raw(`SELECT cache_discount FROM usage_logs WHERE request_id='new'`).Scan(&fresh).Error)
	require.NotNil(t, fresh.CacheDiscount)
	require.InDelta(t, -0.01234567, *fresh.CacheDiscount, 1e-9)

	require.NoError(t, m.Steps(-1), "000118 down must apply cleanly")
}

// Cache-fidelity acceptance for the 1h write tier: the 000119 migration must
// apply cleanly on the real pre-migration table and round-trip down.
func TestUsageCacheCreation1hMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 118)
	db := pg.DB

	insertUsageLog(t, db, "r1", "", "")
	require.NoError(t, m.Steps(1), "000119 up must apply cleanly")

	var zero int64
	require.NoError(t, db.Raw(`SELECT cache_creation_1h_tokens FROM usage_logs WHERE request_id='r1'`).Scan(&zero).Error)
	require.Zero(t, zero)

	require.NoError(t, m.Steps(-1), "000119 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("usage_logs", "cache_creation_1h_tokens"))
}

// The 000120 migration must apply cleanly on both real pre-migration tables
// and round-trip down.
func TestDataLensPromptCacheInputMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 119)
	db := pg.DB

	tables := []string{"datalens_hourly_metrics", "datalens_daily_metrics"}
	for table, bucket := range map[string]string{
		"datalens_hourly_metrics": "hour_bucket",
		"datalens_daily_metrics":  "day_bucket",
	} {
		require.NoError(t, db.Exec(`INSERT INTO `+table+` (org_id, agg_level, `+bucket+`, input_tokens) VALUES (0, 'global', now(), 100)`).Error)
	}
	require.NoError(t, m.Steps(1), "000120 up must apply cleanly")

	for _, table := range tables {
		var zero int64
		require.NoError(t, db.Raw(`SELECT prompt_cache_input_tokens FROM `+table).Scan(&zero).Error)
		require.Zero(t, zero)
	}

	require.NoError(t, m.Steps(-1), "000120 down must apply cleanly")
	for _, table := range tables {
		require.False(t, db.Migrator().HasColumn(table, "prompt_cache_input_tokens"))
	}
}

// Governance master data: the 000128 migration must apply cleanly on the real
// pre-migration shape, leave legacy usage rows unattributed, free a name on
// soft delete, grant the new actions to the system roles and round-trip down.
func TestGovernanceAttributionMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 127)
	db := pg.DB

	insertUsageLog(t, db, "legacy", "", "")
	require.NoError(t, m.Steps(1), "000128 up must apply on the pre-migration shape")

	// A row written before the migration stays unattributed: NULL, not 0.
	var legacy struct {
		UserID, ProjectID, ApplicationID, CostCenterID *int64
	}
	require.NoError(t, db.Raw(`SELECT user_id, project_id, application_id, cost_center_id FROM usage_logs WHERE request_id='legacy'`).Scan(&legacy).Error)
	require.Nil(t, legacy.UserID)
	require.Nil(t, legacy.ProjectID)
	require.Nil(t, legacy.ApplicationID)
	require.Nil(t, legacy.CostCenterID)

	// Unique per organization among undeleted rows only.
	insert := `INSERT INTO cost_centers (org_id, name, created_by_id) VALUES (?, ?, 1)`
	require.NoError(t, db.Exec(insert, 1, "财务").Error)
	require.Error(t, db.Exec(insert, 1, "财务").Error, "the same name twice in one organization")
	require.NoError(t, db.Exec(insert, 2, "财务").Error, "the same name in another organization")
	require.NoError(t, db.Exec(`UPDATE cost_centers SET deleted_at = now() WHERE org_id = 1`).Error)
	require.NoError(t, db.Exec(insert, 1, "财务").Error, "a deleted name frees up")

	// The admin role is synced at boot; the others only get the actions here.
	rows := []struct {
		Role  string
		Count int64
	}{}
	require.NoError(t, db.Raw(`SELECT r.name AS role, COUNT(*) AS count
		FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE rp.action IN ('cost_center:list', 'cost_center:create', 'cost_center:update', 'cost_center:delete',
			'project:list', 'project:create', 'project:update', 'project:delete',
			'application:list', 'application:create', 'application:update', 'application:delete')
		GROUP BY r.name`).Scan(&rows).Error)
	got := map[string]int64{}
	for _, row := range rows {
		got[row.Role] = row.Count
	}
	require.Equal(t, map[string]int64{"admin": 12, "org_admin": 12, "member": 2}, got)

	require.NoError(t, m.Steps(-1), "000128 down must apply cleanly")
	for _, column := range []string{"user_id", "project_id", "application_id", "cost_center_id"} {
		require.False(t, db.Migrator().HasColumn("usage_logs", column))
	}
	require.False(t, db.Migrator().HasColumn("api_keys", "project_id"))
	require.False(t, db.Migrator().HasColumn("teams", "cost_center_id"))
	for _, table := range []string{"cost_centers", "projects", "applications"} {
		require.False(t, db.Migrator().HasTable(table))
	}
	var leftover int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action LIKE 'cost_center:%' OR action LIKE 'project:%' OR action LIKE 'application:%'`).Scan(&leftover).Error)
	require.Zero(t, leftover)
}

// 项目级预算与周期 Token 配额、单 Key 并发（000129）：在真实的 128 形态上迁移，修正告警的目标约束
// （此前 org_id 与 team_id 同时非空会被拒，而写接口总是这样写），并回滚干净。不可 t.Parallel。
func TestProjectBudgetQuotaMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 128)
	db := pg.DB

	// A team for the alert to point at (the foreign key needs a real user).
	require.NoError(t, db.Exec(`INSERT INTO users (id, username, password_hash, display_name, role_id, org_id) VALUES (99, 'mig', 'x', 'mig', 1, 1)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO teams (id, name, display_name, org_id, created_by_id) VALUES (9101, 't9101', 't9101', 1, 99)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO projects (org_id, name, created_by_id) VALUES (1, 'p1', 99)`).Error)

	// 迁移前：带 org_id 的团队告警被旧约束拒掉——这正是写接口一直失败的原因。
	withOrg := `INSERT INTO budget_alerts (org_id, team_id, threshold_pct, webhook_url) VALUES (1, 9101, 50, 'http://example.com/hook')`
	require.Error(t, db.Exec(withOrg).Error, "the old constraint refuses org_id together with a team")

	require.NoError(t, m.Steps(1), "000129 up must apply on the pre-migration shape")

	// 迁移后：org_id 只是归属，目标恰好一个。
	require.NoError(t, db.Exec(withOrg).Error, "an alert may carry its organization")
	require.NoError(t, db.Exec(`INSERT INTO budget_alerts (project_id, threshold_pct, webhook_url) SELECT id, 80, 'http://example.com/hook' FROM projects WHERE name = 'p1'`).Error)
	require.Error(t, db.Exec(`INSERT INTO budget_alerts (team_id, project_id, threshold_pct, webhook_url) SELECT 9101, id, 80, 'http://example.com/hook' FROM projects WHERE name = 'p1'`).Error,
		"two targets are still refused")

	// The quota columns default to "no cap"; a key's concurrency limit to the deployment's.
	var quota struct {
		TokenQuotaLimit  int64
		TokenQuotaPeriod string
	}
	require.NoError(t, db.Raw(`SELECT token_quota_limit, token_quota_period FROM projects WHERE name = 'p1'`).Scan(&quota).Error)
	require.Equal(t, int64(0), quota.TokenQuotaLimit)
	require.Equal(t, "monthly", quota.TokenQuotaPeriod)
	require.True(t, db.Migrator().HasColumn("api_keys", "concurrency_limit"))

	require.NoError(t, m.Steps(-1), "000129 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("budget_alerts", "project_id"))
	require.False(t, db.Migrator().HasColumn("projects", "token_quota_limit"))
	require.False(t, db.Migrator().HasColumn("api_keys", "concurrency_limit"))
	var alerts int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM budget_alerts`).Scan(&alerts).Error)
	require.Equal(t, int64(1), alerts, "the down migration removes the project alert and keeps the team alert")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM budget_alerts WHERE org_id IS NOT NULL`).Scan(&alerts).Error)
	require.Zero(t, alerts, "org_id is cleared so the rows pass the old constraint")
}

// DataLens attribution levels (000130): both pre-aggregation tables get the
// three owner columns and a unique index that rows of the new levels fit
// under; rows written before the migration read NULL there. The down migration
// drops the new levels' rows first — the old index cannot be rebuilt over
// them. Not parallel: dialecttest.PG / t.Chdir.
func TestDataLensAttributionLevelsMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 129)
	db := pg.DB

	tables := map[string]struct{ bucket, upsert string }{
		"datalens_hourly_metrics": {"hour_bucket", "idx_dhm_upsert"},
		"datalens_daily_metrics":  {"day_bucket", "idx_ddm_upsert"},
	}
	// Fixed buckets: the uniqueness checks below insert the same key twice.
	legacyRow := func(table, bucket string) string {
		return `INSERT INTO ` + table + ` (org_id, agg_level, team_id, ` + bucket + `) VALUES (0, 'by_team', 1, '2026-01-01')`
	}
	for table, cols := range tables {
		require.NoError(t, db.Exec(legacyRow(table, cols.bucket)).Error)
	}
	require.NoError(t, m.Steps(1), "000130 up must apply on the pre-migration shape")

	for table, cols := range tables {
		// Rows written before the migration stay unattributed: NULL, not 0.
		var legacy struct{ UserID, ProjectID, CostCenterID *int64 }
		require.NoError(t, db.Raw(`SELECT user_id, project_id, cost_center_id FROM `+table+` WHERE team_id = 1`).Scan(&legacy).Error)
		require.Nil(t, legacy.UserID)
		require.Nil(t, legacy.ProjectID)
		require.Nil(t, legacy.CostCenterID)

		// The rebuilt index tells rows of a new level apart by their owner alone...
		newLevel := `INSERT INTO ` + table + ` (org_id, agg_level, user_id, ` + cols.bucket + `) VALUES (0, 'by_user', ?, '2026-01-01')`
		require.NoError(t, db.Exec(newLevel, 7).Error)
		require.NoError(t, db.Exec(newLevel, 8).Error, "two users in one bucket")
		// ...and still refuses the same row twice, at the old levels as at the new.
		require.Error(t, db.Exec(newLevel, 7).Error, "the same owner twice in one bucket")
		require.Error(t, db.Exec(legacyRow(table, cols.bucket)).Error, "the old levels keep their uniqueness")

		// PostgreSQL normalizes the -1 literal in indexdef, so only the column is matched.
		var def string
		require.NoError(t, db.Raw(`SELECT indexdef::text FROM pg_indexes WHERE indexname = ?`, cols.upsert).Scan(&def).Error)
		for _, col := range []string{"COALESCE(user_id,", "COALESCE(project_id,", "COALESCE(cost_center_id,"} {
			require.Contains(t, def, col)
		}
	}

	require.NoError(t, m.Steps(-1), "000130 down must apply cleanly")
	for table, cols := range tables {
		for _, column := range []string{"user_id", "project_id", "cost_center_id"} {
			require.False(t, db.Migrator().HasColumn(table, column))
		}
		var leftover int64
		require.NoError(t, db.Raw(`SELECT COUNT(*) FROM `+table+` WHERE agg_level IN ('by_user', 'by_project', 'by_cost_center')`).Scan(&leftover).Error)
		require.Zero(t, leftover, "the rows of the removed levels go with them")
		require.Error(t, db.Exec(legacyRow(table, cols.bucket)).Error, "the old unique index is back")
	}
}

// 组织管理员默认能用 DataLens（000131）：在真实的 130 形态上迁移，org_admin 得到六个动作，
// 没有 manage_aggregation（整实例的一轮聚合不是组织内的操作）；回滚只收回 org_admin 的这六条，
// 别的角色手里的 DataLens 动作不受影响。不可 t.Parallel。
func TestOrgAdminDataLensPermissionsMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 130)
	db := pg.DB

	const orgAdminDataLens = `SELECT COUNT(*) FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE r.name = 'org_admin' AND rp.action LIKE 'datalens:%'`
	var count int64
	require.NoError(t, db.Raw(orgAdminDataLens).Scan(&count).Error)
	require.Zero(t, count, "org_admin starts without DataLens")

	require.NoError(t, m.Steps(1), "000131 up must apply on the pre-migration shape")

	var granted []string
	require.NoError(t, db.Raw(`SELECT rp.action FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE r.name = 'org_admin' AND rp.action LIKE 'datalens:%' ORDER BY rp.action`).Scan(&granted).Error)
	require.Equal(t, []string{
		"datalens:create", "datalens:delete", "datalens:export", "datalens:schedule", "datalens:update", "datalens:view",
	}, granted)

	// A role that was given DataLens by hand keeps it across the down migration.
	require.NoError(t, db.Exec(`INSERT INTO roles (name, display_name, is_system, created_at) VALUES ('mig-viewer', 'mig-viewer', false, NOW())`).Error)
	require.NoError(t, db.Exec(`INSERT INTO role_permissions (role_id, action) SELECT id, 'datalens:view' FROM roles WHERE name = 'mig-viewer'`).Error)

	require.NoError(t, m.Steps(-1), "000131 down must apply cleanly")
	require.NoError(t, db.Raw(orgAdminDataLens).Scan(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE r.name = 'mig-viewer' AND rp.action = 'datalens:view'`).Scan(&count).Error)
	require.Equal(t, int64(1), count, "the actions existed before 000131: only org_admin's grants go")
}

// The 000132 migration adds the engine KV prefix cache's write count to
// usage_logs: it must apply cleanly on the real pre-migration table, leave
// existing rows at 0, and round-trip down.
func TestUsageEngineCacheCreatedMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 131)
	db := pg.DB

	insertUsageLog(t, db, "r1", "", "")
	require.NoError(t, m.Steps(1), "000132 up must apply cleanly")

	var zero int64
	require.NoError(t, db.Raw(`SELECT engine_cache_created_tokens FROM usage_logs WHERE request_id='r1'`).Scan(&zero).Error)
	require.Zero(t, zero, "rows written before the column existed read as 0")

	require.NoError(t, m.Steps(-1), "000132 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("usage_logs", "engine_cache_created_tokens"))
}

// The 000151 migration adds the stream-end and estimate markers to usage_logs:
// it must apply cleanly on the real pre-migration shape — by then a table
// partitioned by month (000150), and the columns have to reach every
// partition — leave existing rows unmarked, and round-trip down without
// losing them. 不可 t.Parallel。
func TestUsageStreamEndMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 150)
	db := pg.DB

	// Rows written before the migration: one in a month of its own, one past
	// the months the partitioning laid out, in the default partition.
	month := time.Now().UTC().AddDate(0, 2, 0).Format("2006-01-02 15:04:05+00")
	beyond := time.Now().UTC().AddDate(10, 0, 0).Format("2006-01-02 15:04:05+00")
	insertUsageLog(t, db, "legacy-month", ", created_at", ", '"+month+"'")
	insertUsageLog(t, db, "legacy-default", ", created_at", ", '"+beyond+"'")
	require.NoError(t, m.Steps(1), "000151 up must apply cleanly")

	legacy := func(id string) {
		t.Helper()
		var row struct {
			StreamEnd       string
			TokensEstimated bool
		}
		require.NoError(t, db.Raw(`SELECT stream_end, tokens_estimated FROM usage_logs WHERE request_id = ?`, id).Scan(&row).Error)
		require.Empty(t, row.StreamEnd, "%s: a row written before the column existed is unmarked", id)
		require.False(t, row.TokensEstimated, "%s: a row written before the column existed is unmarked", id)
	}
	legacy("legacy-month")
	legacy("legacy-default")

	insertUsageLog(t, db, "new-month", ", created_at, stream_end, tokens_estimated", ", '"+month+"', 'client_disconnected', true")
	insertUsageLog(t, db, "new-default", ", created_at, stream_end, tokens_estimated", ", '"+beyond+"', 'interrupted', false")
	type marker struct {
		RequestID       string
		StreamEnd       string
		TokensEstimated bool
	}
	var marked []marker
	require.NoError(t, db.Raw(`SELECT request_id, stream_end, tokens_estimated FROM usage_logs WHERE request_id LIKE 'new-%' ORDER BY request_id`).Scan(&marked).Error)
	require.Equal(t, []marker{{"new-default", "interrupted", false}, {"new-month", "client_disconnected", true}}, marked,
		"the longest value fits the column, in every partition")

	require.NoError(t, m.Steps(-1), "000151 down must apply cleanly")
	require.False(t, db.Migrator().HasColumn("usage_logs", "stream_end"))
	require.False(t, db.Migrator().HasColumn("usage_logs", "tokens_estimated"))
	var survived int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM usage_logs WHERE request_id LIKE 'legacy-%' OR request_id LIKE 'new-%'`).Scan(&survived).Error)
	require.EqualValues(t, 4, survived, "rollback drops columns, not rows")
}

// Key 申领（000134）：在真实的 133 形态上迁移，建表、两个索引齐全，三个系统角色各拿到
// 该拿的动作；回滚把表和所有角色手里的这两个动作一并清掉。不可 t.Parallel。
func TestKeyRequestMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 133)
	db := pg.DB

	require.NoError(t, m.Steps(1), "000134 up must apply on the pre-migration shape")

	require.True(t, db.Migrator().HasTable("key_requests"))
	for _, column := range []string{
		"org_id", "project_id", "application_id", "new_application_name", "name", "team_id",
		"allowed_models", "max_budget", "budget_period", "expires_at", "concurrency_limit", "reason",
		"status", "created_by", "reviewed_by", "review_comment", "reviewed_at",
		"claim_deadline", "claimed_at", "api_key_id",
	} {
		require.True(t, db.Migrator().HasColumn("key_requests", column), column)
	}
	for _, index := range []string{"idx_key_requests_org_status", "idx_key_requests_created_by"} {
		require.True(t, db.Migrator().HasIndex("key_requests", index), index)
	}

	// A row with only the required columns takes the defaults the model declares.
	require.NoError(t, db.Exec(`INSERT INTO key_requests (org_id, project_id, name, created_by) VALUES (1, 1, 'kr', 1)`).Error)
	var row struct {
		Status, BudgetPeriod, NewAppName string
		MaxBudget                        float64
		Concurrency                      int
		ApplicationID, ClaimDeadline     *int64
	}
	require.NoError(t, db.Raw(`SELECT status, budget_period, new_application_name, max_budget, concurrency_limit,
		application_id, extract(epoch FROM claim_deadline)::bigint AS claim_deadline FROM key_requests`).Scan(&row).Error)
	require.Equal(t, "pending", row.Status)
	require.Equal(t, "monthly", row.BudgetPeriod)
	require.Empty(t, row.NewAppName)
	require.Zero(t, row.MaxBudget)
	require.Zero(t, row.Concurrency)
	require.Nil(t, row.ApplicationID)
	require.Nil(t, row.ClaimDeadline)

	rows := []struct {
		Role  string
		Count int64
	}{}
	require.NoError(t, db.Raw(`SELECT r.name AS role, COUNT(*) AS count
		FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE rp.action IN ('key_request:create', 'key_request:review')
		GROUP BY r.name`).Scan(&rows).Error)
	got := map[string]int64{}
	for _, r := range rows {
		got[r.Role] = r.Count
	}
	require.Equal(t, map[string]int64{"admin": 2, "org_admin": 2, "member": 1}, got)

	// A role that was given the actions by hand loses them too: they only exist for this table.
	require.NoError(t, db.Exec(`INSERT INTO roles (name, display_name, is_system, created_at) VALUES ('mig-requester', 'mig-requester', false, NOW())`).Error)
	require.NoError(t, db.Exec(`INSERT INTO role_permissions (role_id, action) SELECT id, 'key_request:create' FROM roles WHERE name = 'mig-requester'`).Error)

	require.NoError(t, m.Steps(-1), "000134 down must apply cleanly")
	require.False(t, db.Migrator().HasTable("key_requests"))
	var leftover int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action IN ('key_request:create', 'key_request:review')`).Scan(&leftover).Error)
	require.Zero(t, leftover)
}

// 上游凭证生命周期（000140）：在真实的 139 形态上迁移，渠道与账号各得一组生命周期字段、
// 账号得 reserved，分配表连同唯一键与目标索引一起建好；回滚把它们全删掉，原有行不受影响。
// 不可 t.Parallel。
func TestUpstreamCredentialLifecycleMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 139)
	db := pg.DB

	require.NoError(t, db.Exec(`INSERT INTO providers (name, display_name, adapter_type, base_url, api_key, extra_config, status) VALUES ('pool', 'pool', 'openai_compatible', 'https://upstream/v1', 'enc://k', '{}'::jsonb, 1)`).Error)
	var providerID int64
	require.NoError(t, db.Raw(`SELECT id FROM providers WHERE name = 'pool'`).Scan(&providerID).Error)
	require.NoError(t, db.Exec(`INSERT INTO provider_accounts (provider_id, name, api_key) VALUES (?, 'alice', 'enc://a')`, providerID).Error)
	for _, table := range []string{"providers", "provider_accounts"} {
		require.False(t, db.Migrator().HasColumn(table, "expires_at"), table)
	}
	require.False(t, db.Migrator().HasTable("provider_account_allocations"))

	require.NoError(t, m.Steps(1), "000140 up must apply on the pre-migration shape")

	lifecycle := []string{
		"expires_at", "rotation_period_days", "rotated_at", "prev_api_key", "prev_key_until",
		"prev_key_used_at", "expiry_reminded_at", "rotation_reminded_at", "rejected_reminded_at",
	}
	for _, table := range []string{"providers", "provider_accounts"} {
		for _, column := range lifecycle {
			require.True(t, db.Migrator().HasColumn(table, column), table+"."+column)
		}
	}
	require.True(t, db.Migrator().HasColumn("provider_accounts", "reserved"))

	// A row that predates the migration has no lifecycle and is not reserved.
	var account struct {
		PrevAPIKey string
		Reserved   bool
		ExpiresAt  *time.Time
	}
	require.NoError(t, db.Raw(`SELECT prev_api_key, reserved, expires_at FROM provider_accounts WHERE name = 'alice'`).Scan(&account).Error)
	require.Empty(t, account.PrevAPIKey)
	require.False(t, account.Reserved)
	require.Nil(t, account.ExpiresAt)

	require.True(t, db.Migrator().HasTable("provider_account_allocations"))
	for _, column := range []string{"account_id", "scope", "target_id", "limit_monthly_requests", "limit_monthly_tokens", "created_by", "created_at", "updated_at"} {
		require.True(t, db.Migrator().HasColumn("provider_account_allocations", column), column)
	}
	for _, index := range []string{"provider_account_allocations_unique", "idx_provider_account_allocations_target"} {
		require.True(t, db.Migrator().HasIndex("provider_account_allocations", index), index)
	}

	// The defaults, the unique key, and the upsert the repository issues.
	require.NoError(t, db.Exec(`INSERT INTO provider_account_allocations (account_id, scope, target_id) VALUES (1, 'team', 5)`).Error)
	var alloc struct {
		LimitMonthlyRequests, LimitMonthlyTokens int64
		CreatedBy                                string
	}
	read := func() {
		t.Helper()
		require.NoError(t, db.Raw(`SELECT limit_monthly_requests, limit_monthly_tokens, created_by FROM provider_account_allocations`).Scan(&alloc).Error)
	}
	read()
	require.Zero(t, alloc.LimitMonthlyRequests)
	require.Zero(t, alloc.LimitMonthlyTokens)
	require.Empty(t, alloc.CreatedBy)
	require.Error(t, db.Exec(`INSERT INTO provider_account_allocations (account_id, scope, target_id) VALUES (1, 'team', 5)`).Error,
		"a subject has at most one allocation per account")
	require.NoError(t, db.Exec(`INSERT INTO provider_account_allocations (account_id, scope, target_id, limit_monthly_requests, created_by)
		VALUES (1, 'team', 5, 100, 'alice')
		ON CONFLICT (account_id, scope, target_id) DO UPDATE
		SET limit_monthly_requests = EXCLUDED.limit_monthly_requests, created_by = EXCLUDED.created_by, updated_at = now()`).Error)
	read()
	require.Equal(t, int64(100), alloc.LimitMonthlyRequests)
	require.Equal(t, "alice", alloc.CreatedBy)
	var rows int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM provider_account_allocations`).Scan(&rows).Error)
	require.Equal(t, int64(1), rows)

	require.NoError(t, m.Steps(-1), "000140 down must apply cleanly")
	require.False(t, db.Migrator().HasTable("provider_account_allocations"))
	for _, table := range []string{"providers", "provider_accounts"} {
		for _, column := range lifecycle {
			require.False(t, db.Migrator().HasColumn(table, column), table+"."+column)
		}
	}
	require.False(t, db.Migrator().HasColumn("provider_accounts", "reserved"))
	var left int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM provider_accounts WHERE name = 'alice'`).Scan(&left).Error)
	require.Equal(t, int64(1), left, "the rows themselves survive the rollback")
}

// 规则路由与算力域（000141）：在真实的 140 形态上迁移，渠道拿到两个标签、
// 账本拿到三列路由留痕、规则表连同唯一键建好、四个角色动作授下去；回滚全部
// 撤销，原有行不受影响。不可 t.Parallel。需要 PostgreSQL；容器未运行时不执行。
func TestRoutingRulesComputeZoneMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 140)
	db := pg.DB

	require.NoError(t, db.Exec(`INSERT INTO providers (name, display_name, adapter_type, base_url, api_key, extra_config, status) VALUES ('mig-zone', 'mig-zone', 'openai_compatible', 'https://upstream/v1', 'enc://k', '{}'::jsonb, 1)`).Error)
	insertUsageLog(t, db, "mig-zone-r1", "", "")
	for _, column := range []string{"compute_zone", "data_classification"} {
		require.False(t, db.Migrator().HasColumn("providers", column), "providers."+column)
	}
	for _, column := range []string{"routing_rule_id", "routing_rule_name", "routing_zone"} {
		require.False(t, db.Migrator().HasColumn("usage_logs", column), "usage_logs."+column)
	}
	require.False(t, db.Migrator().HasTable("routing_rules"))

	require.NoError(t, m.Steps(1), "000141 up must apply on the pre-migration shape")

	// 渠道的两个标签，账本的三列留痕。
	for _, column := range []string{"compute_zone", "data_classification"} {
		require.True(t, db.Migrator().HasColumn("providers", column), "providers."+column)
	}
	for _, column := range []string{"routing_rule_id", "routing_rule_name", "routing_zone"} {
		require.True(t, db.Migrator().HasColumn("usage_logs", column), "usage_logs."+column)
	}

	// 两个新的选路策略进映射表的取值约束：真实库上这条约束会挡住 INSERT，
	// 自动建表的 SQLite 用例看不到它（实测就是在这里 500 的）。
	var migProviderID int64
	require.NoError(t, db.Raw(`SELECT id FROM providers WHERE name = 'mig-zone'`).Scan(&migProviderID).Error)
	for _, strategy := range []string{"priority", "best_path", "least_busy"} {
		require.NoError(t, db.Exec(`INSERT INTO provider_models (provider_id, model_name, provider_model, weight, status, routing_strategy)
			VALUES (?, 'mig-' || ?, 'up', 100, 1, ?)`, migProviderID, strategy, strategy).Error, strategy)
	}

	// 规则表的全部列与唯一键，以及列默认值。
	require.True(t, db.Migrator().HasTable("routing_rules"))
	for _, column := range []string{"org_id", "name", "description", "status", "priority", "model_patterns", "conditions", "action_type", "action_value", "created_by", "created_at", "updated_at"} {
		require.True(t, db.Migrator().HasColumn("routing_rules", column), column)
	}
	require.True(t, db.Migrator().HasIndex("routing_rules", "routing_rules_org_name_unique"), "the (org_id, name) unique key")
	require.True(t, db.Migrator().HasIndex("routing_rules", "idx_routing_rules_org_status"))

	require.Error(t, db.Exec(`INSERT INTO routing_rules (action_type, action_value) VALUES ('pin_zone', 'internal_owned')`).Error,
		"name has no default: a rule must be named")
	require.NoError(t, db.Exec(`INSERT INTO routing_rules (name, action_type, action_value) VALUES ('default-pin', 'pin_zone', 'internal_owned')`).Error)
	var rule struct {
		OrgID         int64
		Status        int16
		Priority      int
		ModelPatterns string
		Conditions    string
		CreatedBy     string
	}
	require.NoError(t, db.Raw(`SELECT org_id, status, priority, model_patterns::text, conditions::text, created_by FROM routing_rules`).Scan(&rule).Error)
	require.Zero(t, rule.OrgID, "platform-level by default")
	require.EqualValues(t, 1, rule.Status)
	require.Equal(t, 100, rule.Priority)
	require.Equal(t, "[]", rule.ModelPatterns)
	require.Equal(t, "[]", rule.Conditions)
	require.Empty(t, rule.CreatedBy)
	require.Error(t, db.Exec(`INSERT INTO routing_rules (org_id, name, action_type, action_value) VALUES (0, 'default-pin', 'pin_zone', 'external_cloud')`).Error,
		"(org_id, name) is unique — a second platform rule of the same name is rejected")
	require.NoError(t, db.Exec(`INSERT INTO routing_rules (org_id, name, action_type, action_value) VALUES (7, 'default-pin', 'pin_zone', 'external_cloud')`).Error,
		"the same name is free in another org")

	// 升级前的账本行带上默认值：没有规则、没有钉域。
	var usage struct {
		RoutingRuleID   int64
		RoutingRuleName string
		RoutingZone     string
	}
	require.NoError(t, db.Raw(`SELECT routing_rule_id, routing_rule_name, routing_zone FROM usage_logs WHERE request_id = 'mig-zone-r1'`).Scan(&usage).Error)
	require.Zero(t, usage.RoutingRuleID)
	require.Empty(t, usage.RoutingRuleName)
	require.Empty(t, usage.RoutingZone)

	// 四个种子动作行：admin 与 org_admin 各拿到读和写。
	rows := []struct {
		Role  string
		Count int64
	}{}
	require.NoError(t, db.Raw(`SELECT r.name AS role, COUNT(*) AS count
		FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE rp.action IN ('routing_rule:list', 'routing_rule:manage')
		GROUP BY r.name`).Scan(&rows).Error)
	got := map[string]int64{}
	for _, r := range rows {
		got[r.Role] = r.Count
	}
	require.Equal(t, map[string]int64{"admin": 2, "org_admin": 2}, got)

	require.NoError(t, m.Steps(-1), "000141 down must apply cleanly")
	require.False(t, db.Migrator().HasTable("routing_rules"))
	for _, column := range []string{"compute_zone", "data_classification"} {
		require.False(t, db.Migrator().HasColumn("providers", column), "providers."+column)
	}
	for _, column := range []string{"routing_rule_id", "routing_rule_name", "routing_zone"} {
		require.False(t, db.Migrator().HasColumn("usage_logs", column), "usage_logs."+column)
	}
	var left int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action IN ('routing_rule:list', 'routing_rule:manage')`).Scan(&left).Error)
	require.Zero(t, left, "the seeded actions go with the table")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM providers WHERE name = 'mig-zone'`).Scan(&left).Error)
	require.Equal(t, int64(1), left, "the rows themselves survive the rollback")
	// 回滚把用了新策略的映射退回默认值，旧约束不再接受它们。
	var strategy string
	require.NoError(t, db.Raw(`SELECT routing_strategy FROM provider_models WHERE model_name = 'mig-priority'`).Scan(&strategy).Error)
	require.Equal(t, "weighted_random", strategy, "a mapping on a new strategy falls back to the default")
	require.Error(t, db.Exec(`UPDATE provider_models SET routing_strategy = 'best_path' WHERE model_name = 'mig-best_path'`).Error,
		"the pre-000141 check constraint is back and refuses best_path")
}

// 汇总查看者与详情动作（000142）：在真实的 141 形态上迁移，所有持有 usage:list 的角色
// 补上 usage:detail，内置的汇总查看者连同三个动作建好；回滚全部撤销，还挂着这个角色
// 的账号挪到 member。不可 t.Parallel。需要 PostgreSQL；容器未运行时不执行。
func TestSummaryViewerMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 141)
	db := pg.DB

	// 一个只持列表权限的角色：代表升级前能点开详情的任何自定义角色。
	require.NoError(t, db.Exec(`INSERT INTO roles (name, display_name, is_system, created_at) VALUES ('mig-rows', 'mig-rows', false, NOW())`).Error)
	require.NoError(t, db.Exec(`INSERT INTO role_permissions (role_id, action) SELECT id, 'usage:list' FROM roles WHERE name = 'mig-rows'`).Error)
	var count int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action = 'usage:detail'`).Scan(&count).Error)
	require.Zero(t, count, "the action does not exist before the migration")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM roles WHERE name = 'summary_viewer'`).Scan(&count).Error)
	require.Zero(t, count)

	require.NoError(t, m.Steps(1), "000142 up must apply on the pre-migration shape")

	// 升级前能列明细的角色，升级后照旧能点开一条。
	rows := []struct {
		Role      string
		HasDetail bool
	}{}
	require.NoError(t, db.Raw(`SELECT r.name AS role,
		EXISTS (SELECT 1 FROM role_permissions d WHERE d.role_id = r.id AND d.action = 'usage:detail') AS has_detail
		FROM roles r
		WHERE EXISTS (SELECT 1 FROM role_permissions l WHERE l.role_id = r.id AND l.action = 'usage:list')`).Scan(&rows).Error)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		require.True(t, r.HasDetail, "role %s lists rows and must keep opening one", r.Role)
	}

	// 汇总查看者：系统角色，恰好三个动作——没有列表、没有详情、没有导出。
	var summary struct {
		IsSystem bool
		Actions  string
	}
	require.NoError(t, db.Raw(`SELECT r.is_system, string_agg(rp.action, ',' ORDER BY rp.action) AS actions
		FROM roles r LEFT JOIN role_permissions rp ON rp.role_id = r.id
		WHERE r.name = 'summary_viewer' GROUP BY r.is_system`).Scan(&summary).Error)
	require.True(t, summary.IsSystem)
	require.Equal(t, "datalens:view,system:password,usage:stats", summary.Actions)

	// 再跑一遍不重复：角色行靠名字去重，权限行靠冲突忽略。
	require.NoError(t, db.Exec(`INSERT INTO roles (name, display_name, is_system, created_at) VALUES ('summary_viewer', 'Summary Viewer', true, NOW()) ON CONFLICT (name) DO NOTHING`).Error)

	var viewerID int64
	require.NoError(t, db.Raw(`SELECT id FROM roles WHERE name = 'summary_viewer'`).Scan(&viewerID).Error)
	require.NoError(t, db.Exec(`INSERT INTO users (id, username, password_hash, display_name, role_id, org_id) VALUES (99, 'mig-summary', 'x', 'mig-summary', ?, 1)`, viewerID).Error)

	require.NoError(t, m.Steps(-1), "000142 down must apply cleanly")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action = 'usage:detail'`).Scan(&count).Error)
	require.Zero(t, count, "the action goes with the migration")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM roles WHERE name = 'summary_viewer'`).Scan(&count).Error)
	require.Zero(t, count)
	var moved int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM users u JOIN roles r ON r.id = u.role_id WHERE u.username = 'mig-summary' AND r.name = 'member'`).Scan(&moved).Error)
	require.Equal(t, int64(1), moved, "an account holding the removed role is moved to member, not left dangling")
}

// 算力资源池纳管（000143）：在真实的 142 形态上迁移，发现源表连同取值约束建好、admin 拿到
// 两个动作位；回滚撤表并收回动作位，发现源登记出来的渠道留下、只摘掉归属标记。
// 不可 t.Parallel。需要 PostgreSQL；容器未运行时不执行。
func TestComputeSourcesMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 142)
	db := pg.DB

	require.NoError(t, db.Exec(`INSERT INTO providers (name, display_name, adapter_type, base_url, api_key, extra_config, status)
		VALUES ('mig-managed', 'mig-managed', 'openai_compatible', 'https://upstream/v1', 'enc://k',
			'{"compute_source_id": 9, "compute_endpoint": "qwen.ns", "compute_misses": 1, "compute_models_path": "/models", "note": "kept"}'::jsonb, 1)`).Error)
	require.False(t, db.Migrator().HasTable("compute_sources"))

	require.NoError(t, m.Steps(1), "000143 up must apply on the pre-migration shape")

	require.True(t, db.Migrator().HasTable("compute_sources"))
	for _, column := range []string{"name", "kind", "status", "config", "credential", "endpoint_api_key", "compute_zone", "interval_sec", "last_sync_at", "sync_status", "last_error", "snapshot", "created_by", "created_at", "updated_at"} {
		require.True(t, db.Migrator().HasColumn("compute_sources", column), column)
	}
	// A new source starts with an empty snapshot and the default zone and interval.
	require.NoError(t, db.Exec(`INSERT INTO compute_sources (name, kind) VALUES ('mig-pool', 'kubernetes')`).Error)
	var source struct {
		ComputeZone string
		IntervalSec int
		Snapshot    string
		Credential  string
	}
	require.NoError(t, db.Raw(`SELECT compute_zone, interval_sec, snapshot::text, credential FROM compute_sources WHERE name = 'mig-pool'`).Scan(&source).Error)
	require.Equal(t, "internal_owned", source.ComputeZone)
	require.Equal(t, 60, source.IntervalSec)
	require.Equal(t, "{}", source.Snapshot)
	require.Empty(t, source.Credential)
	require.Error(t, db.Exec(`INSERT INTO compute_sources (name, kind) VALUES ('mig-bad-kind', 'slurm')`).Error, "only the two kinds are stored")
	require.Error(t, db.Exec(`INSERT INTO compute_sources (name, kind, compute_zone) VALUES ('mig-bad-zone', 'http_json', 'mars')`).Error, "only the two zones are stamped")

	var granted int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
		WHERE r.name = 'admin' AND rp.action IN ('compute_pool:list', 'compute_pool:manage')`).Scan(&granted).Error)
	require.Equal(t, int64(2), granted)

	require.NoError(t, m.Steps(-1), "000143 down must apply cleanly")
	require.False(t, db.Migrator().HasTable("compute_sources"))
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action IN ('compute_pool:list', 'compute_pool:manage')`).Scan(&granted).Error)
	require.Zero(t, granted)
	var extra string
	require.NoError(t, db.Raw(`SELECT extra_config::text FROM providers WHERE name = 'mig-managed'`).Scan(&extra).Error)
	require.JSONEq(t, `{"note": "kept"}`, extra, "the channel stays, as an ordinary one")
}

// 用量计费明细（迁移 000152）：在已经有用量行的库上建出 usage_billing_lines。它是
// 一张普通表，不碰别的表；主键是重放时认出同一事件靠的那一个，三个索引给按时间、
// 按密钥、按组织的汇总。模型与迁移建出来的表要对得上：经模型写一行，原样读回。
// 回退只删这张表，用量行不受影响。不可 t.Parallel。
func TestUsageBillingLinesMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 151)
	db := pg.DB
	insertUsageLog(t, db, "r1", "", "")
	require.False(t, db.Migrator().HasTable("usage_billing_lines"))

	require.NoError(t, m.Steps(1), "000152 up must apply cleanly")
	require.True(t, db.Migrator().HasTable("usage_billing_lines"))

	var indexes []string
	require.NoError(t, db.Raw(`SELECT indexname FROM pg_indexes WHERE tablename = 'usage_billing_lines' ORDER BY indexname`).Scan(&indexes).Error)
	require.Equal(t, []string{
		"idx_usage_billing_lines_api_key_created", "idx_usage_billing_lines_created_at",
		"idx_usage_billing_lines_org_created", "usage_billing_lines_pkey",
	}, indexes)

	list := 2.0
	line := &UsageBillingLine{
		// The column keeps whole microseconds: written with more, the time
		// would not read back as the same instant.
		EventID: "e1", LineNo: 1, CreatedAt: time.Now().Truncate(time.Microsecond), OrgID: 1, APIKeyID: 2, ModelUsed: "m", Currency: "CNY",
		Meter: BillingMeterCacheRead, Unit: "token", Quantity: 8000,
		SupplierUnitPrice: 0.2, ListUnitPrice: &list, CustomerUnitPrice: 0.24,
		SupplierAmount: 1.6, CustomerAmount: 1.92,
		Attrs: datatypes.JSON(`{"estimated":true}`),
	}
	require.NoError(t, db.Create(line).Error)
	var back UsageBillingLine
	require.NoError(t, db.Where("event_id = ? AND line_no = ?", "e1", 1).First(&back).Error)
	// jsonb keeps a spacing of its own ("{"estimated": true}"): attrs are the
	// same JSON, and every other column reads back as it was written.
	assert.JSONEq(t, `{"estimated":true}`, string(back.Attrs))
	line.Attrs, back.Attrs = nil, nil
	assert.Equal(t, *line, back, "a line reads back as it was written")
	line.Attrs = datatypes.JSON(`{"estimated":true}`)

	// The same line again — a replay of the event — is a no-op.
	replay := db.Clauses(clause.OnConflict{DoNothing: true}).Create(line)
	require.NoError(t, replay.Error)
	assert.Zero(t, replay.RowsAffected, "the replay conflicts on the primary key and is skipped")

	// A negative quantity is not a metered amount.
	negative := &UsageBillingLine{EventID: "e1", LineNo: 2, CreatedAt: time.Now().Truncate(time.Microsecond), Currency: "CNY", Meter: BillingMeterInput, Unit: "token", Quantity: -1}
	require.Error(t, db.Create(negative).Error)

	require.NoError(t, m.Steps(-1), "000152 down must apply cleanly")
	require.False(t, db.Migrator().HasTable("usage_billing_lines"))
	var usageRows int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM usage_logs`).Scan(&usageRows).Error)
	assert.EqualValues(t, 1, usageRows, "rollback drops the lines table, not usage rows")
}
