-- usage_logs.request_id 精确检索索引（sqlite 链尾 123 → 124）。
CREATE INDEX IF NOT EXISTS idx_usage_logs_request_id
    ON usage_logs (request_id);
