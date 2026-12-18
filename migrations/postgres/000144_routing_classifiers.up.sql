-- 路由决策模型：外置分类服务把请求打成标签（任务类型、敏感度…），规则里用标签做条件；
-- 影子模式只记账不生效。三张表：分类器、样本（标注与评测用）、评测报告；账本上加两列，
-- 记这一笔请求分类器的结论。
-- postgres 链尾 143 → 144，与 overlay 保留区间（106–110、126）无交集。
-- 设计见 docs/design/routing-decision-model.md。

-- 分类器。org_id = 0 是平台级分类器，对所有组织生效；组织自己的分类器优先于平台级的。
-- credential 是访问分类服务的 Bearer 令牌，密文引用，不回显。
-- labels 是词表：标签键 → 候选值（JSON 对象）；config 是发送选项（随请求发送的请求头名、摘录字数）。
CREATE TABLE IF NOT EXISTS routing_classifiers (
    id              BIGSERIAL PRIMARY KEY,
    org_id          BIGINT NOT NULL DEFAULT 0,
    name            VARCHAR(64) NOT NULL,
    description     VARCHAR(255) NOT NULL DEFAULT '',
    status          SMALLINT NOT NULL DEFAULT 1,
    mode            VARCHAR(16) NOT NULL DEFAULT 'shadow',
    endpoint        VARCHAR(512) NOT NULL DEFAULT '',
    credential      TEXT NOT NULL DEFAULT '',
    model           VARCHAR(128) NOT NULL DEFAULT '',
    timeout_ms      INT NOT NULL DEFAULT 500,
    min_confidence  DOUBLE PRECISION NOT NULL DEFAULT 0,
    sample_rate     DOUBLE PRECISION NOT NULL DEFAULT 0,
    max_samples     INT NOT NULL DEFAULT 2000,
    model_patterns  JSONB NOT NULL DEFAULT '[]',
    labels          JSONB NOT NULL DEFAULT '{}',
    config          JSONB NOT NULL DEFAULT '{}',
    created_by      VARCHAR(64) NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT routing_classifiers_org_name_unique UNIQUE (org_id, name),
    CONSTRAINT chk_routing_classifiers_mode CHECK (mode IN ('shadow', 'enforce')),
    CONSTRAINT chk_routing_classifiers_timeout CHECK (timeout_ms BETWEEN 50 AND 3000),
    CONSTRAINT chk_routing_classifiers_confidence CHECK (min_confidence >= 0 AND min_confidence <= 1),
    CONSTRAINT chk_routing_classifiers_sample CHECK (sample_rate >= 0 AND sample_rate <= 1)
);

-- 样本：发给分类器的内容（请求的模型、文本摘录、计数）、它当时的答案、人工标注的正确答案。
-- 只在分类器的采样率大于 0 时留存，每个分类器最多保留 max_samples 条。
CREATE TABLE IF NOT EXISTS routing_classifier_samples (
    id            BIGSERIAL PRIMARY KEY,
    classifier_id BIGINT NOT NULL,
    org_id        BIGINT NOT NULL DEFAULT 0,
    model         VARCHAR(128) NOT NULL DEFAULT '',
    prompt        TEXT NOT NULL,
    tool_count    INT NOT NULL DEFAULT 0,
    context_length BIGINT NOT NULL DEFAULT 0,
    gold          JSONB NOT NULL DEFAULT '{}',
    predicted     JSONB NOT NULL DEFAULT '{}',
    labeled_at    TIMESTAMPTZ,
    labeled_by    VARCHAR(64) NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_routing_classifier_samples_classifier ON routing_classifier_samples (classifier_id, id);
CREATE INDEX IF NOT EXISTS idx_routing_classifier_samples_org ON routing_classifier_samples (org_id);

-- 评测报告：分类器在已标注样本上的答案与正确答案的比对，按标签键逐次留存。
CREATE TABLE IF NOT EXISTS routing_classifier_evals (
    id             BIGSERIAL PRIMARY KEY,
    classifier_id  BIGINT NOT NULL,
    org_id         BIGINT NOT NULL DEFAULT 0,
    label_key      VARCHAR(64) NOT NULL,
    status         VARCHAR(16) NOT NULL,
    samples        INT NOT NULL DEFAULT 0,
    correct        INT NOT NULL DEFAULT 0,
    accuracy       DOUBLE PRECISION NOT NULL DEFAULT 0,
    low_confidence INT NOT NULL DEFAULT 0,
    per_label      JSONB NOT NULL DEFAULT '{}',
    confusion      JSONB NOT NULL DEFAULT '[]',
    duration_ms    BIGINT NOT NULL DEFAULT 0,
    error          VARCHAR(512) NOT NULL DEFAULT '',
    created_by     VARCHAR(64) NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_routing_classifier_evals_classifier ON routing_classifier_evals (classifier_id, id);

-- 账本留痕：这一笔请求分类器的结论（标签、置信度；未应答时记原因）。未分类的请求为 0 / NULL。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS classifier_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS classifier_detail JSONB;

-- 把管理动作授给既有部署上的系统角色。超管的角色启动时会自动补齐，org_admin 不会。
INSERT INTO role_permissions (role_id, action)
SELECT r.id, v.action FROM roles r, (VALUES
  ('routing_classifier:list'),   -- 看分类器、样本、评测报告
  ('routing_classifier:manage')  -- 增改删分类器、标注样本、跑评测
) AS v(action)
WHERE r.name IN ('admin', 'org_admin')
ON CONFLICT DO NOTHING;
