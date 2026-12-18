-- 对外仅汇总呈现：内置「汇总查看者」角色，并把单条用量详情从列表权限里拆出来。
-- postgres 链尾 141 → 142，与 overlay 保留区间（106–110、126）无交集。
-- 设计见 docs/design/summary-only-access.md。

-- usage:detail：读单条用量记录——含提示词与回复的那一份。此前它和列表共用
-- usage:list，凡能列明细的角色都能读到内容。升级前能列明细的角色照旧能点开
-- 一条：给所有持有 usage:list 的角色补上 usage:detail；之后管理员可以按需
-- 从「只看汇总」的角色上把它摘掉。
INSERT INTO role_permissions (role_id, action)
SELECT rp.role_id, 'usage:detail' FROM role_permissions rp
WHERE rp.action = 'usage:list'
  AND NOT EXISTS (
    SELECT 1 FROM role_permissions x WHERE x.role_id = rp.role_id AND x.action = 'usage:detail'
  );

-- 汇总查看者：只读本组织的汇总——统计、趋势、分布、归因、对账汇总与 DataLens 报表。
-- 没有列表、没有详情、没有导出：持有它的账号在接口层面就读不到任何一行明细。
INSERT INTO roles (name, display_name, is_system, created_at)
VALUES ('summary_viewer', 'Summary Viewer', true, NOW())
ON CONFLICT (name) DO NOTHING;

INSERT INTO role_permissions (role_id, action)
SELECT r.id, v.action FROM roles r, (VALUES
  ('usage:stats'),   -- 统计、趋势、分布、归因、对账汇总（趋势与分布接口对 usage:list 也放行）
  ('datalens:view'), -- DataLens 报表与查询（Pro）；导出与排期是另外的动作位
  ('system:password') -- 改自己的密码
) AS v(action)
WHERE r.name = 'summary_viewer' AND r.is_system = true
ON CONFLICT DO NOTHING;
