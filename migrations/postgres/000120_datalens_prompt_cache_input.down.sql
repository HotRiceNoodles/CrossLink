ALTER TABLE datalens_hourly_metrics DROP COLUMN IF EXISTS prompt_cache_input_tokens;
ALTER TABLE datalens_daily_metrics DROP COLUMN IF EXISTS prompt_cache_input_tokens;
