-- 治理主数据：成本中心、项目、应用三张表，以及用量记录上的归属列。postgres 链尾 127 → 128，
-- 与 overlay 保留区间（106–110、126）无交集。
-- 不建外键：三张表与 teams、api_keys 都是软删，级联删除永远不会触发。
-- 表建在社区链，管理接口在商业 overlay、按企业版档位放行（同 teams、organizations）。
CREATE TABLE IF NOT EXISTS cost_centers (
    id            BIGSERIAL PRIMARY KEY,
    org_id        BIGINT NOT NULL,
    name          VARCHAR(128) NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    status        SMALLINT NOT NULL DEFAULT 1,
    created_by_id BIGINT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at    TIMESTAMPTZ NULL
);
-- 名称唯一只约束未删除的行：删掉的名称可以复用，软删的行留给历史用量查名字。
CREATE UNIQUE INDEX IF NOT EXISTS idx_cost_centers_org_name
    ON cost_centers (org_id, name) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_cost_centers_org ON cost_centers (org_id);

-- 项目的预算字段在第 1 波次第 2 段之前只存不用。
CREATE TABLE IF NOT EXISTS projects (
    id            BIGSERIAL PRIMARY KEY,
    org_id        BIGINT NOT NULL,
    team_id       BIGINT NULL,
    name          VARCHAR(128) NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    status        SMALLINT NOT NULL DEFAULT 1,
    budget_limit  DECIMAL(12,2) NOT NULL DEFAULT 0,
    budget_period VARCHAR(16) NOT NULL DEFAULT 'monthly',
    created_by_id BIGINT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at    TIMESTAMPTZ NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_org_name
    ON projects (org_id, name) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_projects_org ON projects (org_id);
CREATE INDEX IF NOT EXISTS idx_projects_team ON projects (team_id) WHERE team_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS applications (
    id            BIGSERIAL PRIMARY KEY,
    org_id        BIGINT NOT NULL,
    project_id    BIGINT NOT NULL,
    name          VARCHAR(128) NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    status        SMALLINT NOT NULL DEFAULT 1,
    created_by_id BIGINT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at    TIMESTAMPTZ NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_applications_project_name
    ON applications (project_id, name) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_applications_project ON applications (project_id);
CREATE INDEX IF NOT EXISTS idx_applications_org ON applications (org_id);

-- 团队挂成本中心；Key 标注所属的项目与应用。
ALTER TABLE teams ADD COLUMN IF NOT EXISTS cost_center_id BIGINT NULL;
ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS project_id BIGINT NULL,
    ADD COLUMN IF NOT EXISTS application_id BIGINT NULL;

-- usage_logs：归属在请求时记一次，之后不随 Key 或团队的归属变化而改写。
-- PostgreSQL 16 分区表父表 ADD COLUMN ... NULL 为 O(1) 元数据操作，自动级联到所有子分区。
-- application_id 不建索引：按应用筛选用时总是连同项目一起，项目索引已经把范围收窄。
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS user_id BIGINT NULL,
    ADD COLUMN IF NOT EXISTS project_id BIGINT NULL,
    ADD COLUMN IF NOT EXISTS application_id BIGINT NULL,
    ADD COLUMN IF NOT EXISTS cost_center_id BIGINT NULL;
CREATE INDEX IF NOT EXISTS idx_usage_logs_user_id
    ON usage_logs (user_id) WHERE user_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_usage_logs_project_id
    ON usage_logs (project_id) WHERE project_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_usage_logs_cost_center_id
    ON usage_logs (cost_center_id) WHERE cost_center_id IS NOT NULL;

-- 把新动作授给既有部署上的系统角色。超管的角色启动时会自动补齐，org_admin 与 member 不会。
-- member 得到两个只读动作：自助创建 Key 时要能选项目和应用。
INSERT INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'cost_center:list'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'cost_center:create'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'cost_center:update'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'cost_center:delete'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'project:list'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'project:create'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'project:update'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'project:delete'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'application:list'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'application:create'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'application:update'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'application:delete'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'cost_center:list'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'cost_center:create'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'cost_center:update'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'cost_center:delete'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'project:list'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'project:create'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'project:update'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'project:delete'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'application:list'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'application:create'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'application:update'),
    ((SELECT id FROM roles WHERE name = 'org_admin'), 'application:delete'),
    ((SELECT id FROM roles WHERE name = 'member'), 'project:list'),
    ((SELECT id FROM roles WHERE name = 'member'), 'application:list')
ON CONFLICT DO NOTHING;
