ALTER TABLE usage_logs DROP COLUMN IF EXISTS loop_depth;
ALTER TABLE usage_logs DROP COLUMN IF EXISTS prompt_hash;
DROP TABLE IF EXISTS budget_alert_events;
ALTER TABLE budget_alerts DROP COLUMN IF EXISTS channels;
-- webhook_url 原本 NOT NULL；只配了邮件 / IM 通道的规则回滚后要补一个空串才过约束。
UPDATE budget_alerts SET webhook_url = '' WHERE webhook_url IS NULL;
ALTER TABLE budget_alerts ALTER COLUMN webhook_url SET NOT NULL;
