-- No-op down: a soft-deleted row in organization_members cannot safely distinguish
-- rows pruned by 000147 from memberships previously removed by an administrator.
SELECT 1;
