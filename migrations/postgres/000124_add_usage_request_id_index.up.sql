-- usage_logs.request_id 精确检索索引（支持日志页按 request_id 一次还原）。
-- postgres 链尾 123 → 124，与 overlay 保留区间（106–110）无交集。
-- 非唯一索引兼容 PostgreSQL 16 分区表父表级联创建。
CREATE INDEX IF NOT EXISTS idx_usage_logs_request_id
    ON usage_logs (request_id);
