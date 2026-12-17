-- 撤销 000140：先删分配关系表，再删渠道与账号上的生命周期字段。
DROP TABLE IF EXISTS provider_account_allocations;

ALTER TABLE provider_accounts DROP COLUMN IF EXISTS reserved;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS rotation_reminded_at;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS rejected_reminded_at;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS expiry_reminded_at;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS prev_key_used_at;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS prev_key_until;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS prev_api_key;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS rotated_at;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS rotation_period_days;
ALTER TABLE provider_accounts DROP COLUMN IF EXISTS expires_at;

ALTER TABLE providers DROP COLUMN IF EXISTS rotation_reminded_at;
ALTER TABLE providers DROP COLUMN IF EXISTS rejected_reminded_at;
ALTER TABLE providers DROP COLUMN IF EXISTS expiry_reminded_at;
ALTER TABLE providers DROP COLUMN IF EXISTS prev_key_used_at;
ALTER TABLE providers DROP COLUMN IF EXISTS prev_key_until;
ALTER TABLE providers DROP COLUMN IF EXISTS prev_api_key;
ALTER TABLE providers DROP COLUMN IF EXISTS rotated_at;
ALTER TABLE providers DROP COLUMN IF EXISTS rotation_period_days;
ALTER TABLE providers DROP COLUMN IF EXISTS expires_at;
