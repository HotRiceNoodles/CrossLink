-- DataLens attribution levels (by_user, by_project, by_cost_center): the three
-- attribution owners get a column on both pre-aggregation tables. The unique
-- indexes spell their dimension columns out, so both are rebuilt to include
-- the new ones. This runs inside the migration's transaction — CONCURRENTLY is
-- not available here (000092 / 000094 made the same trade) — so each table is
-- locked while its index is rebuilt.

ALTER TABLE datalens_hourly_metrics
    ADD COLUMN IF NOT EXISTS user_id BIGINT,
    ADD COLUMN IF NOT EXISTS project_id BIGINT,
    ADD COLUMN IF NOT EXISTS cost_center_id BIGINT;

DROP INDEX IF EXISTS idx_dhm_upsert;
CREATE UNIQUE INDEX idx_dhm_upsert ON datalens_hourly_metrics (
    org_id, agg_level,
    COALESCE(team_id, -1), COALESCE(api_key_id, -1),
    COALESCE(provider_id, -1),
    COALESCE(user_id, -1), COALESCE(project_id, -1), COALESCE(cost_center_id, -1),
    COALESCE(model_name, ''),
    COALESCE(route_type, ''), status_group, hour_bucket
);

CREATE INDEX idx_dhm_user_hour        ON datalens_hourly_metrics (org_id, user_id, hour_bucket)        WHERE user_id IS NOT NULL;
CREATE INDEX idx_dhm_project_hour     ON datalens_hourly_metrics (org_id, project_id, hour_bucket)     WHERE project_id IS NOT NULL;
CREATE INDEX idx_dhm_cost_center_hour ON datalens_hourly_metrics (org_id, cost_center_id, hour_bucket) WHERE cost_center_id IS NOT NULL;

ALTER TABLE datalens_daily_metrics
    ADD COLUMN IF NOT EXISTS user_id BIGINT,
    ADD COLUMN IF NOT EXISTS project_id BIGINT,
    ADD COLUMN IF NOT EXISTS cost_center_id BIGINT;

DROP INDEX IF EXISTS idx_ddm_upsert;
CREATE UNIQUE INDEX idx_ddm_upsert ON datalens_daily_metrics (
    org_id, agg_level,
    COALESCE(team_id, -1), COALESCE(api_key_id, -1),
    COALESCE(provider_id, -1),
    COALESCE(user_id, -1), COALESCE(project_id, -1), COALESCE(cost_center_id, -1),
    COALESCE(model_name, ''),
    COALESCE(route_type, ''), status_group, day_bucket
);

CREATE INDEX idx_ddm_user_day        ON datalens_daily_metrics (org_id, agg_level, user_id, day_bucket)        WHERE user_id IS NOT NULL;
CREATE INDEX idx_ddm_project_day     ON datalens_daily_metrics (org_id, agg_level, project_id, day_bucket)     WHERE project_id IS NOT NULL;
CREATE INDEX idx_ddm_cost_center_day ON datalens_daily_metrics (org_id, agg_level, cost_center_id, day_bucket) WHERE cost_center_id IS NOT NULL;
