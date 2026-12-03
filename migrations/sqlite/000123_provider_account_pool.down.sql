DROP INDEX IF EXISTS idx_usage_logs_provider_account_id;
ALTER TABLE usage_logs DROP COLUMN affinity_hit;
ALTER TABLE usage_logs DROP COLUMN plan_overflow;
ALTER TABLE usage_logs DROP COLUMN provider_account_id;
DROP TABLE IF EXISTS provider_accounts;
