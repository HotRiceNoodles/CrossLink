DROP INDEX IF EXISTS idx_capability_members_priority;
ALTER TABLE capability_members DROP COLUMN weight;
ALTER TABLE capability_members DROP COLUMN priority;
ALTER TABLE capabilities DROP COLUMN cross_tier_failover;
