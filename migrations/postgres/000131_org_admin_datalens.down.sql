-- These actions existed before 000131 and other roles may hold them: only the
-- org_admin role's grants go.
DELETE FROM role_permissions
WHERE action IN (
    'datalens:view', 'datalens:create', 'datalens:update', 'datalens:delete', 'datalens:export', 'datalens:schedule'
)
  AND role_id = (SELECT id FROM roles WHERE name = 'org_admin');
