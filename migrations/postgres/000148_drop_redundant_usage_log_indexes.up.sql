-- usage_logs：删掉 6 个冗余索引（数据库性能评估，2026-12-19）。
-- 这张表每写一行要维护 30 个索引，其中这 6 个给不了任何复合索引给不了的访问路径：
--   idx_usage_logs_api_key_id       被 (api_key_id, created_at) 的前缀覆盖
--   idx_usage_logs_org_id           被 (org_id, created_at) 的前缀覆盖
--   idx_usage_logs_team_id          被 (team_id, created_at) 的前缀覆盖
--   idx_usage_logs_model_requested  被 (model_requested, created_at) 的前缀覆盖
--   idx_usage_logs_fallback         部分索引，它答得了的查询 (fallback_count, created_at) 一样答得了
--   idx_usage_logs_currency         单币种结算后没有查询按币种筛选
-- 外键 ON DELETE SET NULL 找引用行时走同一批复合索引，行为不变。
-- idx_usage_logs_status_code 保留：用量页和路由统计的“只看 429”靠它。
--
-- golang-migrate 把每个迁移包在事务里，DROP INDEX CONCURRENTLY 进不了事务，所以用普通
-- DROP INDEX：它只改目录、删文件，持有表的排他锁只有毫秒级。usage_logs 是分区表时，
-- 删父表索引级联到各分区。
DROP INDEX IF EXISTS idx_usage_logs_api_key_id;
DROP INDEX IF EXISTS idx_usage_logs_org_id;
DROP INDEX IF EXISTS idx_usage_logs_team_id;
DROP INDEX IF EXISTS idx_usage_logs_model_requested;
DROP INDEX IF EXISTS idx_usage_logs_fallback;
DROP INDEX IF EXISTS idx_usage_logs_currency;
