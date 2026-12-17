-- 上游凭证与 Token 包的生命周期：到期日、轮换周期、轮换时的双密钥宽限，
-- 以及把账号（Token 包）定向分配给组织 / 团队 / 项目的分配关系。
-- postgres 链尾 139 → 140，与 overlay 保留区间（106–110、126）无交集。

-- 渠道与账号各带同一组字段。expires_at 在 providers 上是上游 Key 的到期时间，
-- 在 provider_accounts 上是套餐的到期日；两个都只用于提醒与展示，不改变路由。
-- rotation_period_days 为空 = 不要求定期轮换；下一次轮换时间 = rotated_at + 周期。
-- prev_api_key 是轮换时留下的上一把密钥（与 api_key 同样的加密引用），只在
-- prev_key_until 之前有效：新密钥被上游拒绝时网关用它重试；过了期限由扫描器清空。
-- *_reminded_at 是提醒扫描器的去重标记（过期 / 待轮换 / 新密钥被拒各一个）。
ALTER TABLE providers ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS rotation_period_days INT NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS rotated_at TIMESTAMPTZ NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS prev_api_key TEXT NOT NULL DEFAULT '';
ALTER TABLE providers ADD COLUMN IF NOT EXISTS prev_key_until TIMESTAMPTZ NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS prev_key_used_at TIMESTAMPTZ NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS expiry_reminded_at TIMESTAMPTZ NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS rotation_reminded_at TIMESTAMPTZ NULL;
ALTER TABLE providers ADD COLUMN IF NOT EXISTS rejected_reminded_at TIMESTAMPTZ NULL;

ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS rotation_period_days INT NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS rotated_at TIMESTAMPTZ NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS prev_api_key TEXT NOT NULL DEFAULT '';
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS prev_key_until TIMESTAMPTZ NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS prev_key_used_at TIMESTAMPTZ NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS expiry_reminded_at TIMESTAMPTZ NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS rotation_reminded_at TIMESTAMPTZ NULL;
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS rejected_reminded_at TIMESTAMPTZ NULL;
-- reserved：保留包。true 时不进共享池，只有分配关系里的主体能用它。
ALTER TABLE provider_accounts ADD COLUMN IF NOT EXISTS reserved BOOLEAN NOT NULL DEFAULT FALSE;

-- 分配关系：一个账号对一个主体（组织 / 团队 / 项目）一行，主体内唯一。
-- 包内限额按 UTC 自然月计，0 = 不限；超限后这个账号对该主体不再可用。
-- account_id 不建外键（账号是软删）；删除分配关系是物理删除，历史在审计日志里。
CREATE TABLE IF NOT EXISTS provider_account_allocations (
    id                     BIGSERIAL PRIMARY KEY,
    account_id             BIGINT NOT NULL,
    scope                  VARCHAR(16) NOT NULL,
    target_id              BIGINT NOT NULL,
    limit_monthly_requests BIGINT NOT NULL DEFAULT 0,
    limit_monthly_tokens   BIGINT NOT NULL DEFAULT 0,
    created_by             VARCHAR(64) NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT provider_account_allocations_unique UNIQUE (account_id, scope, target_id)
);
CREATE INDEX IF NOT EXISTS idx_provider_account_allocations_target
    ON provider_account_allocations (scope, target_id);
