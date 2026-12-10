-- Track the originating plan-pool provider on overflowed usage rows so
-- multi-pool models attribute pay-as-you-go overflow accurately instead of
-- duplicating it across every pool that maps the model.
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS plan_overflow_from_provider_id BIGINT NULL;
