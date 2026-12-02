ALTER TABLE datalens_hourly_metrics ADD COLUMN total_billable_cost DECIMAL(20,8) NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN total_billable_cost DECIMAL(20,8) NOT NULL DEFAULT 0;
