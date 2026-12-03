-- 套餐账号池：一个 provider 下挂多把上游 Key（Coding / Token Plan 企业共享，
-- docs/design/coding-token-plan-pool.md §4）。sqlite 链尾 122 → 123。
CREATE TABLE IF NOT EXISTS provider_accounts (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_id      INTEGER NOT NULL,
    name             TEXT NOT NULL,
    api_key          TEXT NOT NULL,
    key_prefix       TEXT NOT NULL DEFAULT '',
    key_fingerprint  TEXT NOT NULL DEFAULT '',
    weight           INTEGER NOT NULL DEFAULT 100,
    priority         INTEGER NOT NULL DEFAULT 1,
    status           INTEGER NOT NULL DEFAULT 1,
    plan_tier        TEXT NOT NULL DEFAULT '',
    quota_config     TEXT NOT NULL DEFAULT '{}',
    extra_headers    TEXT NOT NULL DEFAULT '{}',
    cooldown_until   DATETIME NULL,
    cooldown_reason  TEXT NOT NULL DEFAULT '',
    cooldown_detail  TEXT NOT NULL DEFAULT '',
    last_used_at     DATETIME NULL,
    created_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at       DATETIME NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_provider_accounts_provider_name
    ON provider_accounts (provider_id, name);
CREATE INDEX IF NOT EXISTS idx_provider_accounts_provider_status
    ON provider_accounts (provider_id, status);
CREATE INDEX IF NOT EXISTS idx_provider_accounts_fingerprint
    ON provider_accounts (provider_id, key_fingerprint);

ALTER TABLE usage_logs ADD COLUMN provider_account_id INTEGER NULL;
ALTER TABLE usage_logs ADD COLUMN plan_overflow INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_logs ADD COLUMN affinity_hit INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_provider_account_id
    ON usage_logs (provider_account_id);
