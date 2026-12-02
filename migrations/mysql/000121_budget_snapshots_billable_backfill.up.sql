-- 1. Backfill missing org_id on historical budget_snapshots rows so org-scoped
-- admins can query BudgetHistory.
UPDATE budget_snapshots bs
JOIN teams t ON t.id = bs.target_id
SET bs.org_id = t.org_id
WHERE bs.target_type = 'team' AND bs.org_id IS NULL;

UPDATE budget_snapshots bs
JOIN api_keys k ON k.id = bs.target_id
SET bs.org_id = k.org_id
WHERE bs.target_type = 'key' AND bs.org_id IS NULL;

UPDATE budget_snapshots
SET org_id = target_id
WHERE target_type = 'org' AND org_id IS NULL;

-- 2. Recompute historical spent on the customer-billable basis from usage_logs
-- whenever matching rows exist (preserving older snapshots whose usage_logs
-- have already been purged).
UPDATE budget_snapshots bs
SET bs.spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.api_key_id = bs.target_id
      AND (
          (CHAR_LENGTH(bs.period_key) = 7 AND DATE_FORMAT(u.created_at, '%Y-%m') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 10 AND DATE_FORMAT(u.created_at, '%Y-%m-%d') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 8 AND DATE_FORMAT(u.created_at, '%x-W%v') = bs.period_key)
      )
)
WHERE bs.target_type = 'key'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.api_key_id = bs.target_id
      AND (
          (CHAR_LENGTH(bs.period_key) = 7 AND DATE_FORMAT(u.created_at, '%Y-%m') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 10 AND DATE_FORMAT(u.created_at, '%Y-%m-%d') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 8 AND DATE_FORMAT(u.created_at, '%x-W%v') = bs.period_key)
      )
  );

UPDATE budget_snapshots bs
SET bs.spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.team_id = bs.target_id
      AND (
          (CHAR_LENGTH(bs.period_key) = 7 AND DATE_FORMAT(u.created_at, '%Y-%m') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 10 AND DATE_FORMAT(u.created_at, '%Y-%m-%d') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 8 AND DATE_FORMAT(u.created_at, '%x-W%v') = bs.period_key)
      )
)
WHERE bs.target_type = 'team'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.team_id = bs.target_id
      AND (
          (CHAR_LENGTH(bs.period_key) = 7 AND DATE_FORMAT(u.created_at, '%Y-%m') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 10 AND DATE_FORMAT(u.created_at, '%Y-%m-%d') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 8 AND DATE_FORMAT(u.created_at, '%x-W%v') = bs.period_key)
      )
  );

UPDATE budget_snapshots bs
SET bs.spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.org_id = bs.target_id
      AND (
          (CHAR_LENGTH(bs.period_key) = 7 AND DATE_FORMAT(u.created_at, '%Y-%m') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 10 AND DATE_FORMAT(u.created_at, '%Y-%m-%d') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 8 AND DATE_FORMAT(u.created_at, '%x-W%v') = bs.period_key)
      )
)
WHERE bs.target_type = 'org'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.org_id = bs.target_id
      AND (
          (CHAR_LENGTH(bs.period_key) = 7 AND DATE_FORMAT(u.created_at, '%Y-%m') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 10 AND DATE_FORMAT(u.created_at, '%Y-%m-%d') = bs.period_key)
          OR (CHAR_LENGTH(bs.period_key) = 8 AND DATE_FORMAT(u.created_at, '%x-W%v') = bs.period_key)
      )
  );
