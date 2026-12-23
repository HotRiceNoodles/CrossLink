-- 还原 000148 删掉的 6 个索引，定义与当初建它们时一致。
-- 回退在一个事务里重建索引：usage_logs 很大时这一步会长时间持有表的排他锁，
-- 要在生产库回退请先评估窗口。
CREATE INDEX IF NOT EXISTS idx_usage_logs_api_key_id ON usage_logs(api_key_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_org_id ON usage_logs(org_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_team_id ON usage_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_model_requested ON usage_logs(model_requested);
CREATE INDEX IF NOT EXISTS idx_usage_logs_fallback ON usage_logs(fallback_count) WHERE fallback_count > 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_currency ON usage_logs(currency);
