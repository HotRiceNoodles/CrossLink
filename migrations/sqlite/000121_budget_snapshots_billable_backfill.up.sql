-- 1. Backfill missing org_id on historical budget_snapshots rows so org-scoped
-- admins can query BudgetHistory.
UPDATE budget_snapshots
SET org_id = (SELECT org_id FROM teams WHERE teams.id = budget_snapshots.target_id)
WHERE target_type = 'team' AND org_id IS NULL;

UPDATE budget_snapshots
SET org_id = (SELECT org_id FROM api_keys WHERE api_keys.id = budget_snapshots.target_id)
WHERE target_type = 'key' AND org_id IS NULL;

UPDATE budget_snapshots
SET org_id = target_id
WHERE target_type = 'org' AND org_id IS NULL;

-- 2. Recompute historical spent on the customer-billable basis from usage_logs
-- whenever matching rows exist (preserving older snapshots whose usage_logs
-- have already been purged). Matches monthly (YYYY-MM), daily (YYYY-MM-DD),
-- and ISO-8601 weekly (YYYY-Www via each ISO week's Thursday).
UPDATE budget_snapshots
SET spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.api_key_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
)
WHERE target_type = 'key'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.api_key_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
  );

UPDATE budget_snapshots
SET spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.team_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
)
WHERE target_type = 'team'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.team_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
  );

UPDATE budget_snapshots
SET spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.org_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
)
WHERE target_type = 'org'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.org_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
  );
