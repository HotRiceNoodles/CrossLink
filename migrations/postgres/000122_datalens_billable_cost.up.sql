ALTER TABLE datalens_hourly_metrics ADD COLUMN IF NOT EXISTS total_billable_cost DECIMAL(20,8) NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN IF NOT EXISTS total_billable_cost DECIMAL(20,8) NOT NULL DEFAULT 0;
