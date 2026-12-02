ALTER TABLE datalens_hourly_metrics ADD COLUMN total_billable_cost REAL NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN total_billable_cost REAL NOT NULL DEFAULT 0;
