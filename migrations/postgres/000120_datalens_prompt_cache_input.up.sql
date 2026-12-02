ALTER TABLE datalens_hourly_metrics ADD COLUMN IF NOT EXISTS prompt_cache_input_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN IF NOT EXISTS prompt_cache_input_tokens BIGINT NOT NULL DEFAULT 0;
