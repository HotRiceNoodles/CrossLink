ALTER TABLE datalens_hourly_metrics DROP COLUMN cache_creation_tokens;
ALTER TABLE datalens_hourly_metrics DROP COLUMN tiered_requests;
ALTER TABLE datalens_hourly_metrics DROP COLUMN tool_requests;
ALTER TABLE datalens_daily_metrics DROP COLUMN cache_creation_tokens;
ALTER TABLE datalens_daily_metrics DROP COLUMN tiered_requests;
ALTER TABLE datalens_daily_metrics DROP COLUMN tool_requests;
