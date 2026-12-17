-- Delivery history of DataLens report schedules.
-- A failed delivery used to leave only a log line while the schedule read as
-- run. One row per attempt — a run of the scheduler or a test sent from the
-- console (is_test) — with the outcome of each channel in results.
CREATE TABLE datalens_schedule_deliveries (
    id          BIGSERIAL PRIMARY KEY,
    org_id      BIGINT NOT NULL,
    schedule_id BIGINT NOT NULL,
    is_test     BOOLEAN NOT NULL DEFAULT false,
    status      VARCHAR(16) NOT NULL,
    rows        INT NOT NULL DEFAULT 0,
    duration_ms BIGINT NOT NULL DEFAULT 0,
    error       TEXT,
    results     JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_by  BIGINT NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_dsd_schedule ON datalens_schedule_deliveries (schedule_id);
