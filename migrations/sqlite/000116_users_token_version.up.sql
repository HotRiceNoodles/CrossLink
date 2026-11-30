-- 000116: per-user token version. Bumping it (password change, privilege loss,
-- disablement) revokes every admin JWT issued to the user before the bump —
-- including the copies the auto-refresh keeps alive. Session revocation, audit #15.
ALTER TABLE users ADD COLUMN token_version INTEGER NOT NULL DEFAULT 0;
