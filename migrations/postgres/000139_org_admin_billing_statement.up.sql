-- 组织管理员默认能看本组织的月度账单（计费口径；上游成本与利润对他为空）。
-- 没给 billing:profit 与 billing:reconcile：利润看板读的是全平台的上游成本，
-- 供应商账单对账是平台对供应商的事，两者都只属于平台管理员。
-- billing:statement 这个动作随 000137 一起进 role.go，超管的角色启动时会自动补齐；
-- 这里只补 org_admin 这个既有部署上的系统角色（同 000131 给它补 DataLens）。
-- postgres 链尾 138 → 139，与 overlay 保留区间（106–110、126）无交集。
INSERT INTO role_permissions (role_id, action)
SELECT r.id, 'billing:statement'
FROM roles r
WHERE r.name = 'org_admin'
ON CONFLICT DO NOTHING;
