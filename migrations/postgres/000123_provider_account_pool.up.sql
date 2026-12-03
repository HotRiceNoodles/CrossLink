-- 套餐账号池：一个 provider 下挂多把上游 Key（Coding / Token Plan 企业共享，
-- docs/design/coding-token-plan-pool.md §4）。postgres 链尾 122 → 123，
-- 与 overlay 保留区间（106–110）无交集。
-- 不建外键：providers 与 provider_accounts 均为软删，级联删除永远不会触发，
-- 三方言的外键开关反而各不相同。
CREATE TABLE IF NOT EXISTS provider_accounts (
    id               BIGSERIAL PRIMARY KEY,
    provider_id      BIGINT NOT NULL,
    name             VARCHAR(64) NOT NULL,
    api_key          TEXT NOT NULL,
    key_prefix       VARCHAR(24) NOT NULL DEFAULT '',
    key_fingerprint  VARCHAR(64) NOT NULL DEFAULT '',
    weight           INT NOT NULL DEFAULT 100,
    priority         INT NOT NULL DEFAULT 1,
    status           SMALLINT NOT NULL DEFAULT 1,
    plan_tier        VARCHAR(32) NOT NULL DEFAULT '',
    quota_config     JSONB NOT NULL DEFAULT '{}'::jsonb,
    extra_headers    JSONB NOT NULL DEFAULT '{}'::jsonb,
    cooldown_until   TIMESTAMPTZ NULL,
    cooldown_reason  VARCHAR(64) NOT NULL DEFAULT '',
    cooldown_detail  TEXT NOT NULL DEFAULT '',
    last_used_at     TIMESTAMPTZ NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at       TIMESTAMPTZ NULL
);
-- 名称唯一键覆盖软删行：删除时沿用 providers 的改名惯例（<name>#del#<id>），
-- 让名称可以立即复用。
CREATE UNIQUE INDEX IF NOT EXISTS idx_provider_accounts_provider_name
    ON provider_accounts (provider_id, name);
CREATE INDEX IF NOT EXISTS idx_provider_accounts_provider_status
    ON provider_accounts (provider_id, status);
-- 指纹（sha256(明文 Key)）只用于池内查重，非唯一：软删行不参与判定，由应用层兜底。
CREATE INDEX IF NOT EXISTS idx_provider_accounts_fingerprint
    ON provider_accounts (provider_id, key_fingerprint);

-- usage_logs：记录命中的套餐账号、是否溢出到按量付费、是否命中粘性绑定。
-- PostgreSQL 16 分区表父表 ADD COLUMN ... DEFAULT 为 O(1) 元数据操作，自动级联到所有子分区。
-- 不加外键、不加唯一索引：分区表的唯一索引必须包含分区键。
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS provider_account_id BIGINT NULL,
    ADD COLUMN IF NOT EXISTS plan_overflow BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS affinity_hit BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX IF NOT EXISTS idx_usage_logs_provider_account_id
    ON usage_logs (provider_account_id) WHERE provider_account_id IS NOT NULL;
