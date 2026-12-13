-- 组织管理员默认能用 DataLens：查看、另存、修改、删除、导出自己的报表，以及定时报表。
-- 没给 datalens:manage_aggregation：立即聚合跑的是整个实例的一轮，不是组织内的操作。
-- DataLens 的动作早已存在，超管的角色启动时会自动补齐；这里只补 org_admin 这个既有部署上的系统角色。
INSERT INTO role_permissions (role_id, action)
SELECT r.id, v.action FROM roles r, (VALUES
    ('datalens:view'),
    ('datalens:create'),
    ('datalens:update'),
    ('datalens:delete'),
    ('datalens:export'),
    ('datalens:schedule')
) AS v(action)
WHERE r.name = 'org_admin'
ON CONFLICT DO NOTHING;
