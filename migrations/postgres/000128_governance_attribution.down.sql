DELETE FROM role_permissions WHERE action IN (
    'cost_center:list', 'cost_center:create', 'cost_center:update', 'cost_center:delete',
    'project:list', 'project:create', 'project:update', 'project:delete',
    'application:list', 'application:create', 'application:update', 'application:delete'
);
DROP INDEX IF EXISTS idx_usage_logs_cost_center_id;
DROP INDEX IF EXISTS idx_usage_logs_project_id;
DROP INDEX IF EXISTS idx_usage_logs_user_id;
ALTER TABLE usage_logs
    DROP COLUMN IF EXISTS cost_center_id,
    DROP COLUMN IF EXISTS application_id,
    DROP COLUMN IF EXISTS project_id,
    DROP COLUMN IF EXISTS user_id;
ALTER TABLE api_keys
    DROP COLUMN IF EXISTS application_id,
    DROP COLUMN IF EXISTS project_id;
ALTER TABLE teams DROP COLUMN IF EXISTS cost_center_id;
DROP TABLE IF EXISTS applications;
DROP TABLE IF EXISTS projects;
DROP TABLE IF EXISTS cost_centers;
