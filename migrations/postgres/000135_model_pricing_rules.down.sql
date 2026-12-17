-- pricing:manage 是 000135 才有的动作：表没了它就没有意义，所有角色手里的一并收回。
DELETE FROM role_permissions WHERE action = 'pricing:manage';

DROP INDEX IF EXISTS idx_usage_logs_provider_model_created;
ALTER TABLE usage_logs DROP COLUMN IF EXISTS pricing_detail;
DROP TABLE IF EXISTS model_pricing_rules;
