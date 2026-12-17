-- Key 申领：没有建 Key 权限的账号给项目申请一把 Key，管理员批准后由申请人本人领取。
-- postgres 链尾 133 → 134，与 overlay 保留区间（106–110、126）无交集。
-- 不建外键：项目、应用、团队、用户、api_keys 都是软删，级联删除永远不会触发。
-- 表建在社区链，管理接口在商业 overlay、按企业版档位放行（同 cost_centers、projects、applications）。
-- 明文 Key 不落库：领取那一刻才签发，接口只返回这一次。
CREATE TABLE IF NOT EXISTS key_requests (
    id                   BIGSERIAL PRIMARY KEY,
    org_id               BIGINT NOT NULL,
    project_id           BIGINT NOT NULL,
    -- 归属的既有应用；为空而 new_application_name 非空时，批准那一刻在项目下登记
    application_id       BIGINT NULL,
    new_application_name VARCHAR(128) NOT NULL DEFAULT '',
    name                 VARCHAR(128) NOT NULL,
    team_id              BIGINT NULL,
    allowed_models       JSONB NULL,
    max_budget           DECIMAL(12,4) NOT NULL DEFAULT 0,
    budget_period        VARCHAR(16) NOT NULL DEFAULT 'monthly',
    expires_at           TIMESTAMPTZ NULL,
    concurrency_limit    INT NOT NULL DEFAULT 0,
    reason               TEXT NOT NULL DEFAULT '',
    -- pending → approved → claimed；pending → rejected / withdrawn；
    -- approved 过了 claim_deadline 还没领的，读出来按 expired 显示，再领时落库
    status               VARCHAR(16) NOT NULL DEFAULT 'pending',
    created_by           BIGINT NOT NULL,
    reviewed_by          BIGINT NULL,
    review_comment       TEXT NOT NULL DEFAULT '',
    reviewed_at          TIMESTAMPTZ NULL,
    claim_deadline       TIMESTAMPTZ NULL,
    claimed_at           TIMESTAMPTZ NULL,
    api_key_id           BIGINT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 审批人按组织找待办，申请人翻自己的申请。
CREATE INDEX IF NOT EXISTS idx_key_requests_org_status ON key_requests (org_id, status, id DESC);
CREATE INDEX IF NOT EXISTS idx_key_requests_created_by ON key_requests (created_by, id DESC);

-- 把新动作授给既有部署上的系统角色。超管的角色启动时会自动补齐，org_admin 与 member 不会。
-- member 得到 key_request:create：申领本来就是给没有 key:create 的账号用的；审批另算。
INSERT INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'key_request:create'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'key_request:review'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'key_request:create'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'key_request:review'),
    ((SELECT id FROM roles WHERE name = 'member'), 'key_request:create')
ON CONFLICT DO NOTHING;
