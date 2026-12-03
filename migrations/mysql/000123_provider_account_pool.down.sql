DROP INDEX idx_usage_logs_provider_account_id ON usage_logs;
ALTER TABLE usage_logs
    DROP COLUMN affinity_hit,
    DROP COLUMN plan_overflow,
    DROP COLUMN provider_account_id;
DROP TABLE IF EXISTS provider_accounts;
