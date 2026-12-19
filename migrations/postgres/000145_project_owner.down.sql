-- 回滚 000145。负责人只是登记项，没有别的表引用它，直接删列。
DROP INDEX IF EXISTS idx_projects_owner;
ALTER TABLE projects DROP COLUMN IF EXISTS owner_user_id;
