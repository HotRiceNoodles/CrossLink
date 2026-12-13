-- 能力组成员的调度字段：层级（数字小的优先）与同层权重（见 internal/model/capability.go）。
-- 存量行按质量分回填层级：(100 - quality_score) / 10，整数除法，质量分 100 → 0 层、90 → 1 层。
-- 不同质量分的成员因此各成一层，保持原先「质量分高的优先」；同分的成员落在同一层等权。
-- 权重一律 100。
ALTER TABLE capability_members ADD COLUMN priority INTEGER NOT NULL DEFAULT 0;
ALTER TABLE capability_members ADD COLUMN weight INTEGER NOT NULL DEFAULT 100;
UPDATE capability_members SET priority = (100 - LEAST(GREATEST(quality_score, 0), 100)) / 10;
CREATE INDEX IF NOT EXISTS idx_capability_members_priority ON capability_members (capability_id, priority);

-- 组级开关：入口层全部失败后是否降到下一层。存量能力组保持原行为（允许）。
ALTER TABLE capabilities ADD COLUMN cross_tier_failover SMALLINT NOT NULL DEFAULT 1;
