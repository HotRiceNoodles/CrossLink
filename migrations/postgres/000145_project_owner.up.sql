-- 第 1 波次的后续项 8d：项目的负责人。postgres 链尾 144 → 145，与 overlay 保留区间（106–110、126）无交集。
--
-- 只作登记与展示：说明这个项目由谁负责，不参与鉴权、归因与配额。NULL 表示没有指定。
-- 写入时校验负责人是本组织启用中的用户（projects.go）；之后被停用或删除的账号，这里保留编号，
-- 列表照常回显名称并标出已删除。不建外键：与 created_by_id 同一做法，删账号不连带动项目。
ALTER TABLE projects ADD COLUMN IF NOT EXISTS owner_user_id BIGINT NULL;
CREATE INDEX IF NOT EXISTS idx_projects_owner ON projects (owner_user_id) WHERE owner_user_id IS NOT NULL;
