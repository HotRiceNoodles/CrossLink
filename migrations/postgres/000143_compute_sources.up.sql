-- 算力资源池纳管：发现源表（Kubernetes 集群，或任何能以 JSON 列出推理端点的平台），
-- 以及两个 Pro 档的动作位。渠道不另建表：发现源登记出来的推理端点就是一行普通的
-- providers（算力域为自有算力），靠 extra_config 里的 compute_source_id 说明归属。
-- postgres 链尾 142 → 143，与 overlay 保留区间（106–110、126）无交集。
-- 设计见 docs/design/compute-pool-adapter.md。

CREATE TABLE IF NOT EXISTS compute_sources (
    id               BIGSERIAL PRIMARY KEY,
    name             VARCHAR(64) NOT NULL,
    kind             VARCHAR(32) NOT NULL,
    status           SMALLINT NOT NULL DEFAULT 1,
    config           JSONB NOT NULL DEFAULT '{}',
    -- 访问平台用的凭证（Kubernetes 的 ServiceAccount 令牌、JSON 地址的 Bearer）。
    -- 密文引用，不回显。
    credential       TEXT NOT NULL DEFAULT '',
    -- 发现出来的推理端点自己要的 API Key（如带 --api-key 启动的 vLLM）。密文引用，不回显。
    endpoint_api_key TEXT NOT NULL DEFAULT '',
    compute_zone     VARCHAR(32) NOT NULL DEFAULT 'internal_owned',
    interval_sec     INT NOT NULL DEFAULT 60,
    last_sync_at     TIMESTAMPTZ,
    sync_status      VARCHAR(16) NOT NULL DEFAULT '',
    last_error       TEXT NOT NULL DEFAULT '',
    snapshot         JSONB NOT NULL DEFAULT '{}',
    created_by       VARCHAR(64) NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT compute_sources_name_unique UNIQUE (name),
    CONSTRAINT chk_compute_sources_kind CHECK (kind IN ('kubernetes', 'http_json')),
    CONSTRAINT chk_compute_sources_zone CHECK (compute_zone IN ('internal_owned', 'external_cloud'))
);

INSERT INTO role_permissions (role_id, action)
SELECT r.id, v.action FROM roles r, (VALUES
  ('compute_pool:list'),   -- 看算力池与发现源
  ('compute_pool:manage')  -- 增改删发现源、立即同步、试连接
) AS v(action)
WHERE r.name = 'admin'
ON CONFLICT DO NOTHING;
