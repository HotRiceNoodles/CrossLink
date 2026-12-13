-- The rows of the three attribution levels differ only in the columns this
-- migration removes: they have to go before the old unique index is rebuilt,
-- or every owner but the first in a bucket would collide. The aggregator
-- rewrites these levels from usage_logs on the next start.
DELETE FROM datalens_hourly_metrics WHERE agg_level IN ('by_user', 'by_project', 'by_cost_center');
DELETE FROM datalens_daily_metrics  WHERE agg_level IN ('by_user', 'by_project', 'by_cost_center');
DELETE FROM datalens_agg_status     WHERE agg_level IN ('by_user', 'by_project', 'by_cost_center');

DROP INDEX IF EXISTS idx_dhm_upsert;
CREATE UNIQUE INDEX idx_dhm_upsert ON datalens_hourly_metrics (
    org_id, agg_level,
    COALESCE(team_id, -1), COALESCE(api_key_id, -1),
    COALESCE(provider_id, -1), COALESCE(model_name, ''),
    COALESCE(route_type, ''), status_group, hour_bucket
);

DROP INDEX IF EXISTS idx_dhm_user_hour;
DROP INDEX IF EXISTS idx_dhm_project_hour;
DROP INDEX IF EXISTS idx_dhm_cost_center_hour;

ALTER TABLE datalens_hourly_metrics
    DROP COLUMN IF EXISTS user_id,
    DROP COLUMN IF EXISTS project_id,
    DROP COLUMN IF EXISTS cost_center_id;

DROP INDEX IF EXISTS idx_ddm_upsert;
CREATE UNIQUE INDEX idx_ddm_upsert ON datalens_daily_metrics (
    org_id, agg_level,
    COALESCE(team_id, -1), COALESCE(api_key_id, -1),
    COALESCE(provider_id, -1), COALESCE(model_name, ''),
    COALESCE(route_type, ''), status_group, day_bucket
);

DROP INDEX IF EXISTS idx_ddm_user_day;
DROP INDEX IF EXISTS idx_ddm_project_day;
DROP INDEX IF EXISTS idx_ddm_cost_center_day;

ALTER TABLE datalens_daily_metrics
    DROP COLUMN IF EXISTS user_id,
    DROP COLUMN IF EXISTS project_id,
    DROP COLUMN IF EXISTS cost_center_id;
