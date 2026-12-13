-- 第 1 波次第 2 段：项目级预算与周期 Token 配额、单 Key 并发上限。postgres 链尾 128 → 129，
-- 与 overlay 保留区间（106–110、126）无交集。
--
-- budget_alerts 加 project_id：项目也能挂预算告警。顺带修正目标约束——000047 把 org_id 也算进
-- 「恰好一个非空」，而写接口总是同时写 org_id 和 team_id / key_id，从那之后新建告警一直被这条
-- 约束拒掉。现在约束只看三个目标列，org_id 只表示归属（平台视角为空）。
ALTER TABLE budget_alerts ADD COLUMN IF NOT EXISTS project_id BIGINT;
CREATE INDEX IF NOT EXISTS idx_budget_alerts_project ON budget_alerts(project_id);
ALTER TABLE budget_alerts DROP CONSTRAINT IF EXISTS chk_alert_target;
ALTER TABLE budget_alerts ADD CONSTRAINT chk_alert_target CHECK (
    (team_id IS NOT NULL)::int +
    (key_id IS NOT NULL)::int +
    (project_id IS NOT NULL)::int = 1
);

-- 项目的周期 Token 配额：本周期内输入加输出的 Token 上限，0 表示不限；周期与预算周期各自独立。
ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS token_quota_limit BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS token_quota_period VARCHAR(16) NOT NULL DEFAULT 'monthly';

-- 单 Key 并发上限：0 表示沿用部署配置的 Key 级并发。计数是单进程的。
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS concurrency_limit INTEGER NOT NULL DEFAULT 0;
