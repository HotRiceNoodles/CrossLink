-- 分时段计价与阶梯计价：规则挂在「渠道 × 模型」映射上，三种 kind 共用一张表。
--   time_window   星期 + 起止分钟 + 时区 + 生效日期，输入 / 输出各一个倍率
--   context_tier  按单次请求的输入 Token 分档，绝对单价或倍率
--   volume_tier   按日 / 周 / 月累计 Token 分档，倍率（累计量记在 Redis，丢了从 usage_logs 重建）
-- postgres 链尾 134 → 135，与 overlay 保留区间（106–110、126）无交集。
-- 表建在社区链：路由与结算两侧都要读它；管理接口在商业 overlay、按 Pro 档位放行。
CREATE TABLE IF NOT EXISTS model_pricing_rules (
    id                BIGSERIAL PRIMARY KEY,
    -- 映射是硬删 + 软删并存：硬删级联清掉规则，软删的映射不再有流量，规则留着无害
    provider_model_id BIGINT NOT NULL REFERENCES provider_models(id) ON DELETE CASCADE,
    kind              VARCHAR(16) NOT NULL,
    name              VARCHAR(64) NOT NULL DEFAULT '',
    -- 时段：ISO 星期位图（周一 = 1 … 周日 = 64），0 = 每天；[start, end) 分钟，
    -- start == end = 全天，start > end = 跨午夜（days 记起始日）
    days_of_week      SMALLINT NOT NULL DEFAULT 0,
    start_minute      SMALLINT NOT NULL DEFAULT 0,
    end_minute        SMALLINT NOT NULL DEFAULT 0,
    timezone          VARCHAR(64) NOT NULL DEFAULT '',
    -- 生效日期（含两端，YYYY-MM-DD，按 timezone 的日历日）；为空 = 不限
    effective_from    DATE,
    effective_to      DATE,
    -- 阶梯：volume_tier 的累计周期 daily | weekly | monthly；档位 [min_tokens, max_tokens)
    period            VARCHAR(16) NOT NULL DEFAULT '',
    min_tokens        BIGINT NOT NULL DEFAULT 0,
    max_tokens        BIGINT,
    -- 效果：绝对单价（每千 Token）与倍率；为空 = 该分量不改动
    input_price       DECIMAL(10,6),
    output_price      DECIMAL(10,6),
    input_multiplier  DECIMAL(8,4),
    output_multiplier DECIMAL(8,4),
    status            SMALLINT NOT NULL DEFAULT 1,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_model_pricing_rules_model ON model_pricing_rules (provider_model_id, status);

-- 账本留痕：这一笔命中了哪些规则、有效单价是多少（JSON，未命中规则的请求为 NULL）。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS pricing_detail JSONB;

-- 用量阶梯的累计计数丢了以后，按「渠道 × 上游模型」从账本重建当期累计量。
CREATE INDEX IF NOT EXISTS idx_usage_logs_provider_model_created
    ON usage_logs (provider_id, model_used, created_at);

-- 把管理动作授给既有部署上的系统角色。超管的角色启动时会自动补齐，org_admin 不会。
INSERT INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'pricing:manage'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'pricing:manage')
ON CONFLICT DO NOTHING;
