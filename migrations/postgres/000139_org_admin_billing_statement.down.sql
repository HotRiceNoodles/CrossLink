-- billing:statement 是 000137 新增的动作，但其他角色（包括超管）可能已经持有：
-- 只收回 org_admin 的这一条授予。
DELETE FROM role_permissions
WHERE action = 'billing:statement'
  AND role_id = (SELECT id FROM roles WHERE name = 'org_admin');
