-- 撤销 000143：发现源表与两个动作位去掉。它登记出来的渠道留下——那是一行行
-- 能用的自有算力通道——只摘掉归属标记，之后按普通渠道对待。
UPDATE providers
SET extra_config = extra_config - 'compute_source_id' - 'compute_endpoint' - 'compute_misses' - 'compute_models_path'
WHERE extra_config ? 'compute_source_id';

DROP TABLE IF EXISTS compute_sources;
DELETE FROM role_permissions WHERE action IN ('compute_pool:list', 'compute_pool:manage');
