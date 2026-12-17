-- 预算预警的多通道与留痕，以及循环调用识别要用的两列。
-- postgres 链尾 137 → 138，与 overlay 保留区间（106–110、126）无交集。

-- 预算预警规则带通道列表：webhook / 邮件 / 飞书 / 钉钉 / 企微，元素见
-- model.AlertChannel。旧的单一 webhook_url 继续有效——channels 为空而 webhook_url
-- 非空时按一个 webhook 通道发；只配了邮件或 IM 的规则 webhook_url 为空。
ALTER TABLE budget_alerts ALTER COLUMN webhook_url DROP NOT NULL;
ALTER TABLE budget_alerts ADD COLUMN IF NOT EXISTS channels JSONB NOT NULL DEFAULT '[]';

-- 预警记录：每发一次留一行，发到哪些通道、各自成没成功。规则删了记录留着
-- （alert_id 不做外键），界面上「预警记录」看的就是这张表。
CREATE TABLE IF NOT EXISTS budget_alert_events (
    id             BIGSERIAL PRIMARY KEY,
    alert_id       BIGINT NOT NULL,
    org_id         BIGINT,
    scope          VARCHAR(16) NOT NULL,
    target_id      BIGINT NOT NULL,
    threshold_pct  SMALLINT NOT NULL,
    spent          DECIMAL(16,8) NOT NULL,
    budget         DECIMAL(16,8) NOT NULL,
    usage_pct      DECIMAL(8,2) NOT NULL,
    period_type    VARCHAR(16) NOT NULL,
    period_key     VARCHAR(16) NOT NULL,
    -- budget_warning | budget_critical | budget_exhausted | threshold
    level          VARCHAR(16) NOT NULL,
    channels       JSONB NOT NULL DEFAULT '[]',
    -- sent | partial | failed
    status         VARCHAR(16) NOT NULL,
    duration_ms    INT NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_budget_alert_events_created ON budget_alert_events (created_at);
CREATE INDEX IF NOT EXISTS idx_budget_alert_events_alert ON budget_alert_events (alert_id);

-- 循环调用识别的逐行信号，记账时算好，检测任务每分钟扫近期账本。
-- prompt_hash：请求体的指纹（去掉 stream / stream_options / user 这类不改变语义的
-- 字段后取 sha256）。同一个 Key 短时间内多行指纹相同 = 同一请求反复提交。只存哈希，
-- 不存内容——关着内容日志也能识别。空串 = 没有请求体可算（例如 multipart）。
-- loop_depth：对话末尾连续重复的助手消息条数（工具调用的 id 不计入比较），1 = 没有
-- 重复，0 = 请求里没有对话结构。同一个会话里这个数一路涨 = 模型在原地打转。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS prompt_hash VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS loop_depth SMALLINT NOT NULL DEFAULT 0;
