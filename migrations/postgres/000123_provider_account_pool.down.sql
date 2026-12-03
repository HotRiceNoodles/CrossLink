DROP INDEX IF EXISTS idx_usage_logs_provider_account_id;
ALTER TABLE usage_logs
    DROP COLUMN IF EXISTS affinity_hit,
    DROP COLUMN IF EXISTS plan_overflow,
    DROP COLUMN IF EXISTS provider_account_id;
DROP TABLE IF EXISTS provider_accounts;
