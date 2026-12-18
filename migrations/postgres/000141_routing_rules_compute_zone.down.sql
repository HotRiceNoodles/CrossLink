-- 撤销 000141：规则表、账本留痕与渠道标签一并去掉；
-- routing_rule:* 动作随表而去，所有角色手里的一并收回。
-- 用了两个新策略的映射先退回默认的加权随机——留着旧约束会挡住回滚。
UPDATE provider_models SET routing_strategy = 'weighted_random' WHERE routing_strategy IN ('priority', 'best_path');
ALTER TABLE provider_models DROP CONSTRAINT IF EXISTS chk_routing_strategy;
ALTER TABLE provider_models ADD CONSTRAINT chk_routing_strategy
    CHECK (routing_strategy IN ('weighted_random', 'round_robin', 'least_latency', 'least_cost', 'canary', 'least_busy'));

DELETE FROM role_permissions WHERE action IN ('routing_rule:list', 'routing_rule:manage');

ALTER TABLE usage_logs DROP COLUMN IF EXISTS routing_zone;
ALTER TABLE usage_logs DROP COLUMN IF EXISTS routing_rule_name;
ALTER TABLE usage_logs DROP COLUMN IF EXISTS routing_rule_id;

DROP TABLE IF EXISTS routing_rules;

ALTER TABLE providers DROP COLUMN IF EXISTS data_classification;
ALTER TABLE providers DROP COLUMN IF EXISTS compute_zone;
