-- 1. Backfill missing org_id on historical budget_snapshots rows so org-scoped
-- admins can query BudgetHistory.
UPDATE budget_snapshots bs
SET org_id = t.org_id
FROM teams t
WHERE bs.target_type = 'team' AND bs.org_id IS NULL AND t.id = bs.target_id;

UPDATE budget_snapshots bs
SET org_id = k.org_id
FROM api_keys k
WHERE bs.target_type = 'key' AND bs.org_id IS NULL AND k.id = bs.target_id;

UPDATE budget_snapshots
SET org_id = target_id
WHERE target_type = 'org' AND org_id IS NULL;

-- 2. Recompute historical spent on the customer-billable basis from usage_logs
-- whenever matching rows exist (preserving older snapshots whose usage_logs
-- have already been purged).
UPDATE budget_snapshots bs
SET spent = agg.total
FROM (
    SELECT u.api_key_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.api_key_id IS NOT NULL GROUP BY 1, 2
    UNION ALL
    SELECT u.api_key_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.api_key_id IS NOT NULL GROUP BY 1, 2
    UNION ALL
    SELECT u.api_key_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'IYYY-"W"IW') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.api_key_id IS NOT NULL GROUP BY 1, 2
) agg
WHERE bs.target_type = 'key' AND bs.target_id = agg.tid AND bs.period_key = agg.pk;

UPDATE budget_snapshots bs
SET spent = agg.total
FROM (
    SELECT u.team_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.team_id IS NOT NULL GROUP BY 1, 2
    UNION ALL
    SELECT u.team_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.team_id IS NOT NULL GROUP BY 1, 2
    UNION ALL
    SELECT u.team_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'IYYY-"W"IW') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.team_id IS NOT NULL GROUP BY 1, 2
) agg
WHERE bs.target_type = 'team' AND bs.target_id = agg.tid AND bs.period_key = agg.pk;

UPDATE budget_snapshots bs
SET spent = agg.total
FROM (
    SELECT u.org_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.org_id IS NOT NULL GROUP BY 1, 2
    UNION ALL
    SELECT u.org_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.org_id IS NOT NULL GROUP BY 1, 2
    UNION ALL
    SELECT u.org_id AS tid,
           to_char(u.created_at AT TIME ZONE 'UTC', 'IYYY-"W"IW') AS pk,
           COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0) AS total
    FROM usage_logs u WHERE u.org_id IS NOT NULL GROUP BY 1, 2
) agg
WHERE bs.target_type = 'org' AND bs.target_id = agg.tid AND bs.period_key = agg.pk;
