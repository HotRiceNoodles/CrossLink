-- 撤销 000142：汇总查看者角色连同它的权限行去掉，usage:detail 这个动作位
-- 从所有角色手里收回。升级时补下去的那一份也一并收回——回滚后的版本里
-- 详情与列表重新共用 usage:list，持有者并不因此少看到什么。
-- 还挂着这个角色的账号先挪到 member，免得留下一个指向不存在角色的 role_id。
UPDATE users u SET role_id = m.id
FROM roles m
WHERE m.name = 'member' AND m.is_system = true
  AND u.role_id IN (SELECT id FROM roles WHERE name = 'summary_viewer');

DELETE FROM role_permissions WHERE role_id IN (SELECT id FROM roles WHERE name = 'summary_viewer');
DELETE FROM roles WHERE name = 'summary_viewer';
DELETE FROM role_permissions WHERE action = 'usage:detail';
