-- 回滚 000129。项目告警的目标列在旧结构里不存在，只能删掉；其余告警把 org_id 清空，
-- 否则「org_id 与 team_id 同时非空」的行过不了旧约束。
ALTER TABLE api_keys DROP COLUMN IF EXISTS concurrency_limit;
ALTER TABLE projects
    DROP COLUMN IF EXISTS token_quota_period,
    DROP COLUMN IF EXISTS token_quota_limit;
ALTER TABLE budget_alerts DROP CONSTRAINT IF EXISTS chk_alert_target;
DELETE FROM budget_alerts WHERE project_id IS NOT NULL;
UPDATE budget_alerts SET org_id = NULL WHERE org_id IS NOT NULL;
DROP INDEX IF EXISTS idx_budget_alerts_project;
ALTER TABLE budget_alerts DROP COLUMN IF EXISTS project_id;
ALTER TABLE budget_alerts ADD CONSTRAINT chk_alert_target CHECK (
    (org_id IS NOT NULL)::int +
    (team_id IS NOT NULL)::int +
    (key_id IS NOT NULL)::int = 1
);
