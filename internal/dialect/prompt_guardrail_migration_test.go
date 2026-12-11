package dialect

// Prompt 护栏改造的迁移回归（规则范围 96、应用配置 97、审核服务 98、
// 独立护栏凭证映射 105）。与 m3_rule_versions_migration_test.go 同一套路：
// 在一次性 PostgreSQL 库上用 golang-migrate 执行仓库里真实的迁移文件，
// 而不是 AutoMigrate 出的结构。
//
//   - 全新安装：从 95 升到 105 不报错，且 95 的结构里不包含
//     scope_mode/api_key_ids（重复列的故障类型）；
//   - 已部署升级：升级前写入的历史规则在升级后得到 scope_mode='all'、
//     api_key_ids 为空，保持「历史规则默认全部 Key」的行为；
//   - 回滚与再升级：down 到 95 移除四张表/三个列，再 up 到 105 可以恢复，
//     历史规则仍在且范围不变；
//   - 模型一致性：迁移建出的表能被 gorm 模型写入并读回。

import (
	"testing"
	"time"

	"github.com/crosslink/internal/guardrail"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 本批次之前链尾 95，之后链尾 105（中间的 000099–000103 是同期的 behavior
// 等迁移，链上一起走）。
const (
	promptGuardrailFrom = 95
	promptGuardrailTo   = 105
)

// guardProfileArtifactCount 统计本批次生成的结构：4 张表 + 3 个列。
func guardProfileArtifactCount(t *testing.T, db *gorm.DB) (tables, columns int64) {
	t.Helper()
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = current_schema()
		  AND table_name IN ('security_profiles','security_profile_versions','security_profile_bindings','review_services')`).Scan(&tables).Error)
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND ((table_name = 'guardrail_rules' AND column_name IN ('scope_mode','api_key_ids'))
		    OR (table_name = 'guard_ingest_tokens' AND column_name = 'api_key_id'))`).Scan(&columns).Error)
	return tables, columns
}

func guardProfileSeedLegacyRule(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO guardrail_rules (org_id, name, type, direction, enabled, config, severity, action)
		VALUES (1, 'legacy-rule', 'keyword_filter', 'request', true, '{"blocklist":["OLDKEY"]}', 'medium', 'block')`).Error, "seed legacy rule")
}

// legacyRuleScope 读回历史规则的范围：scope_mode 与 api_key_ids（NULL = 全部 Key）。
func legacyRuleScope(t *testing.T, db *gorm.DB) (string, *string) {
	t.Helper()
	var row struct {
		ScopeMode string
		APIKeyIDs *string
	}
	require.NoError(t, db.Raw(`SELECT scope_mode, api_key_ids FROM guardrail_rules WHERE name = 'legacy-rule'`).Scan(&row).Error, "read legacy rule")
	return row.ScopeMode, row.APIKeyIDs
}

func TestPromptGuardrailMigrationChain(t *testing.T) {
	t.Run("fresh_install", func(t *testing.T) {
		c := pgChainAt(t, promptGuardrailFrom)
		if tables, columns := guardProfileArtifactCount(t, c.db); tables != 0 || columns != 0 {
			t.Fatalf("本批次之前不应存在新结构，tables=%d columns=%d（全新安装会撞重复列/重复表）", tables, columns)
		}

		c.to(t, promptGuardrailTo)
		if tables, columns := guardProfileArtifactCount(t, c.db); tables != 4 || columns != 3 {
			t.Fatalf("全新安装后结构不完整，tables=%d columns=%d", tables, columns)
		}
	})

	t.Run("deployed_upgrade_defaults_all", func(t *testing.T) {
		c := pgChainAt(t, promptGuardrailFrom)
		guardProfileSeedLegacyRule(t, c.db)

		c.to(t, promptGuardrailTo)

		scope, keyIDs := legacyRuleScope(t, c.db)
		if scope != "all" {
			t.Fatalf("历史规则升级后应为 all，实际 %q", scope)
		}
		if keyIDs != nil {
			t.Fatalf("历史规则的 api_key_ids 应为空，实际 %q", *keyIDs)
		}
	})

	t.Run("down_and_reup", func(t *testing.T) {
		c := pgChainAt(t, promptGuardrailFrom)
		guardProfileSeedLegacyRule(t, c.db)
		c.to(t, promptGuardrailTo)

		c.to(t, promptGuardrailFrom)
		if tables, columns := guardProfileArtifactCount(t, c.db); tables != 0 || columns != 0 {
			t.Fatalf("down 后结构应被移除，tables=%d columns=%d", tables, columns)
		}
		var rules int64
		require.NoError(t, c.db.Raw(`SELECT COUNT(*) FROM guardrail_rules`).Scan(&rules).Error)
		if rules != 1 {
			t.Fatalf("down 不应删除规则行，实际 %d", rules)
		}

		c.to(t, promptGuardrailTo)
		if tables, columns := guardProfileArtifactCount(t, c.db); tables != 4 || columns != 3 {
			t.Fatalf("再升级后结构不完整，tables=%d columns=%d", tables, columns)
		}
		if scope, _ := legacyRuleScope(t, c.db); scope != "all" {
			t.Fatalf("再升级后历史规则仍应为 all，实际 %q", scope)
		}
	})

	t.Run("model_parity", func(t *testing.T) {
		c := pgChainAt(t, promptGuardrailTo)

		profile := guardrail.SecurityProfile{OrgID: 1, Revision: 1, ProfileContent: guardrail.ProfileContent{
			Name: "客服助手", Purpose: "查询订单", AllowedTasks: "查询订单", Forbidden: "修改金额", DataBoundary: "不发送证件号",
		}}
		require.NoError(t, c.db.Create(&profile).Error, "create security profile")
		ver := guardrail.SecurityProfileVersion{ProfileID: profile.ID, Version: 1, Actor: "7",
			CreatedAt: time.Now().UTC().Truncate(time.Second), ProfileContent: profile.ProfileContent}
		require.NoError(t, c.db.Create(&ver).Error, "create security profile version")
		require.NoError(t, c.db.Create(&guardrail.SecurityProfileBinding{APIKeyID: 42, ProfileID: profile.ID}).Error, "create security profile binding")
		svc := guardrail.ReviewService{OrgID: 1, Name: "学生", Kind: "local", Endpoint: "http://10.0.0.8:18081",
			ModelVersion: "student-B", Threshold: 0.7, TimeoutMS: 1500}
		require.NoError(t, c.db.Create(&svc).Error, "create review service")

		var got guardrail.SecurityProfile
		require.NoError(t, c.db.Where("id = ?", profile.ID).First(&got).Error, "read security profile")
		if got.Name != "客服助手" || got.Purpose != "查询订单" || got.Published != 0 {
			t.Fatalf("profile round-trip mismatch: %+v", got)
		}
		var gotSvc guardrail.ReviewService
		require.NoError(t, c.db.Where("id = ?", svc.ID).First(&gotSvc).Error, "read review service")
		if gotSvc.Endpoint != svc.Endpoint || gotSvc.TimeoutMS != 1500 || gotSvc.Threshold != 0.7 || gotSvc.ProviderModelID != 0 {
			t.Fatalf("review service round-trip mismatch: %+v", gotSvc)
		}
		require.Error(t, c.db.Create(&guardrail.SecurityProfileBinding{APIKeyID: 42, ProfileID: profile.ID}).Error, "同一 Key 重复绑定应被主键拒绝")
	})
}
