-- Track the originating plan-pool provider on overflowed usage rows so
-- multi-pool models attribute pay-as-you-go overflow accurately.
ALTER TABLE usage_logs
    ADD COLUMN plan_overflow_from_provider_id BIGINT NULL;
