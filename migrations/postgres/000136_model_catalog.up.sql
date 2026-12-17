-- 模型目录：同一个模型常挂在多个渠道上，版本 / 说明 / 生命周期只能有一份，
-- 按对客户端暴露的 model_name 登记，而不是按渠道映射。
-- org_id = 0 是平台级条目；组织自己的条目优先于平台条目——同名的模型在不同
-- 组织可以各写各的说明，互不串改。
-- 列表只显示仍然挂着的模型（provider_models 里有未删除的映射）；映射全部删掉
-- 后条目留在表里，不再显示。
-- postgres 链尾 135 → 136，与 overlay 保留区间（106–110、126）无交集。
CREATE TABLE IF NOT EXISTS model_catalog (
    org_id        BIGINT NOT NULL DEFAULT 0,
    model_name    VARCHAR(128) NOT NULL,
    display_name  VARCHAR(128) NOT NULL DEFAULT '',
    model_version VARCHAR(64) NOT NULL DEFAULT '',
    description   TEXT NOT NULL DEFAULT '',
    -- beta | ga | deprecated
    lifecycle     VARCHAR(16) NOT NULL DEFAULT 'ga',
    deprecated_at DATE,
    tags          JSONB NOT NULL DEFAULT '[]',
    updated_by    BIGINT NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, model_name)
);
