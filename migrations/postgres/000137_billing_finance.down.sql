DROP TABLE IF EXISTS upstream_bill_lines;
DROP TABLE IF EXISTS upstream_bill_imports;
DROP TABLE IF EXISTS billing_statements;
DROP INDEX IF EXISTS idx_usage_logs_upstream_request_id;
ALTER TABLE usage_logs DROP COLUMN IF EXISTS upstream_request_id;
