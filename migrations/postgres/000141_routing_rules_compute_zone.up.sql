-- 规则路由、算力域与通道选路：渠道的算力域与数据分级标签、路由规则表，
-- 以及账本上的路由留痕（命中的规则与被钉住的算力域）。
-- postgres 链尾 140 → 141，与 overlay 保留区间（106–110、126）无交集。
-- 设计见 docs/design/routing-rules-and-channel-strategies.md。

-- compute_zone：internal_owned 自有算力 / external_cloud 外部算力 / '' 未标记。
-- data_classification：public / internal / confidential / secret / '' 未标注，
-- 只登记和展示，不参与选路。两列对存量渠道都是 ''，行为与升级前一致。
ALTER TABLE providers ADD COLUMN IF NOT EXISTS compute_zone VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE providers ADD COLUMN IF NOT EXISTS data_classification VARCHAR(32) NOT NULL DEFAULT '';

-- 路由规则。org_id = 0 是平台级规则，对所有组织生效。条件全部满足才命中，
-- 按 priority 升序（同值按 id）从上到下评估，命中第一条即停。
CREATE TABLE IF NOT EXISTS routing_rules (
    id             BIGSERIAL PRIMARY KEY,
    org_id         BIGINT NOT NULL DEFAULT 0,
    name           VARCHAR(64) NOT NULL,
    description    VARCHAR(255) NOT NULL DEFAULT '',
    status         SMALLINT NOT NULL DEFAULT 1,
    priority       INT NOT NULL DEFAULT 100,
    model_patterns JSONB NOT NULL DEFAULT '[]',
    conditions     JSONB NOT NULL DEFAULT '[]',
    action_type    VARCHAR(32) NOT NULL,
    action_value   VARCHAR(255) NOT NULL,
    created_by     VARCHAR(64) NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT routing_rules_org_name_unique UNIQUE (org_id, name)
);
CREATE INDEX IF NOT EXISTS idx_routing_rules_org_status ON routing_rules (org_id, status);

-- 账本留痕：这一笔命中了哪条规则、被钉在哪个算力域。护栏重路由时规则编号为 0，
-- 规则名记 guardrail:<护栏规则名>。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS routing_rule_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS routing_rule_name VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS routing_zone VARCHAR(32) NOT NULL DEFAULT '';

-- 把管理动作授给既有部署上的系统角色。超管的角色启动时会自动补齐，org_admin 不会。
INSERT INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'routing_rule:list'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'routing_rule:manage'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'routing_rule:list'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'routing_rule:manage')
ON CONFLICT DO NOTHING;

-- 两个新的选路策略（priority 优先级主备 / best_path 综合最优）进映射表的取值约束
-- （000013 建、000014 改过的 chk_routing_strategy）。不改它，新建或编辑这类映射会被数据库拒掉。
ALTER TABLE provider_models DROP CONSTRAINT IF EXISTS chk_routing_strategy;
ALTER TABLE provider_models ADD CONSTRAINT chk_routing_strategy
    CHECK (routing_strategy IN ('weighted_random', 'round_robin', 'least_latency', 'least_cost', 'canary', 'least_busy', 'priority', 'best_path'));
