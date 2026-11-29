ALTER TABLE datalens_hourly_metrics ADD COLUMN cache_creation_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE datalens_hourly_metrics ADD COLUMN tiered_requests INT NOT NULL DEFAULT 0;
ALTER TABLE datalens_hourly_metrics ADD COLUMN tool_requests INT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN cache_creation_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN tiered_requests INT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN tool_requests INT NOT NULL DEFAULT 0;
