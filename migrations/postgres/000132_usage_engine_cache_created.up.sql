ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS engine_cache_created_tokens INTEGER NOT NULL DEFAULT 0;
