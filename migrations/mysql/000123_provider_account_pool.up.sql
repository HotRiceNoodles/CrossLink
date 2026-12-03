-- 套餐账号池：一个 provider 下挂多把上游 Key（Coding / Token Plan 企业共享，
-- docs/design/coding-token-plan-pool.md §4）。mysql 链尾 122 → 123。
CREATE TABLE IF NOT EXISTS provider_accounts (
    id               BIGINT AUTO_INCREMENT PRIMARY KEY,
    provider_id      BIGINT NOT NULL,
    name             VARCHAR(64) NOT NULL,
    api_key          TEXT NOT NULL,
    key_prefix       VARCHAR(24) NOT NULL DEFAULT '',
    key_fingerprint  VARCHAR(64) NOT NULL DEFAULT '',
    weight           INT NOT NULL DEFAULT 100,
    priority         INT NOT NULL DEFAULT 1,
    status           SMALLINT NOT NULL DEFAULT 1,
    plan_tier        VARCHAR(32) NOT NULL DEFAULT '',
    quota_config     JSON NOT NULL,
    extra_headers    JSON NOT NULL,
    cooldown_until   DATETIME(3) NULL,
    cooldown_reason  VARCHAR(64) NOT NULL DEFAULT '',
    cooldown_detail  TEXT NOT NULL,
    last_used_at     DATETIME(3) NULL,
    created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    deleted_at       DATETIME(3) NULL,
    UNIQUE KEY idx_provider_accounts_provider_name (provider_id, name),
    INDEX idx_provider_accounts_provider_status (provider_id, status),
    INDEX idx_provider_accounts_fingerprint (provider_id, key_fingerprint)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

ALTER TABLE usage_logs
    ADD COLUMN provider_account_id BIGINT NULL,
    ADD COLUMN plan_overflow TINYINT(1) NOT NULL DEFAULT 0,
    ADD COLUMN affinity_hit TINYINT(1) NOT NULL DEFAULT 0;
CREATE INDEX idx_usage_logs_provider_account_id ON usage_logs (provider_account_id);
