-- SQLite full schema for CrossLink Community Edition.
-- Translated from PostgreSQL terminal schema (52 migrations applied).
-- Tables are ordered by foreign key dependency (referenced tables first).

-- ============================================================
-- PRAGMA: enable foreign key enforcement for this connection.
-- GORM/DNS should also set _pragma=foreign_keys(1), but this
-- ensures raw migration execution is safe.
-- ============================================================
PRAGMA foreign_keys = ON;
PRAGMA journal_mode = WAL;

-- ============================================================
-- 1. system_settings — key/value store, no FK dependencies
-- ============================================================
CREATE TABLE system_settings (
    key         TEXT PRIMARY KEY,
    value       TEXT NOT NULL,
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

-- ============================================================
-- 2. roles — RBAC role definitions
--    Column source: 000012 (base), 000036 (deleted_at), 000047 (org_id)
-- ============================================================
CREATE TABLE roles (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT UNIQUE NOT NULL,
    display_name TEXT NOT NULL,
    is_system    INTEGER NOT NULL DEFAULT 0,
    org_id       INTEGER,
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at   TEXT
);

CREATE INDEX IF NOT EXISTS idx_roles_deleted_at ON roles(deleted_at);

-- ============================================================
-- 3. users
--    Column source: 000009 (base), 000012 (role_id, drop role), 000036 (deleted_at),
--                   000044 (preferences), 000047 (org_id), 000050 (email, force_password_change)
-- ============================================================
CREATE TABLE users (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    username              TEXT UNIQUE NOT NULL,
    password_hash         TEXT NOT NULL,
    display_name          TEXT NOT NULL,
    role_id               INTEGER NOT NULL REFERENCES roles(id),
    status                INTEGER NOT NULL DEFAULT 1,
    email                 TEXT,
    force_password_change INTEGER NOT NULL DEFAULT 0,
    preferences           TEXT,
    org_id                INTEGER,
    last_login_at         TEXT,
    created_at            TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at            TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at            TEXT
);

CREATE INDEX IF NOT EXISTS idx_users_role_id ON users(role_id);
CREATE INDEX IF NOT EXISTS idx_users_deleted_at ON users(deleted_at);

-- ============================================================
-- 4. organizations
--    Column source: 000047 (base)
--    Note: plain UNIQUE on name dropped (000051); replaced by partial unique index below.
-- ============================================================
CREATE TABLE organizations (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL,
    display_name    TEXT NOT NULL,
    description     TEXT,
    status          INTEGER NOT NULL DEFAULT 1,
    budget_limit    REAL NOT NULL DEFAULT 0,
    budget_period   TEXT NOT NULL DEFAULT 'monthly',
    rpm_limit       INTEGER NOT NULL DEFAULT 0,
    tpm_limit       INTEGER NOT NULL DEFAULT 0,
    settings        TEXT,
    created_by_id   INTEGER REFERENCES users(id),
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at      TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at      TEXT
);

-- Partial unique index: only enforce uniqueness on non-deleted org names
CREATE UNIQUE INDEX IF NOT EXISTS organizations_name_active_idx
    ON organizations(name) WHERE deleted_at IS NULL;

-- ============================================================
-- 5. organization_members
--    Column source: 000047 (base)
-- ============================================================
CREATE TABLE organization_members (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id     INTEGER NOT NULL REFERENCES organizations(id),
    user_id    INTEGER NOT NULL REFERENCES users(id),
    role       TEXT NOT NULL,
    joined_at  TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at TEXT,
    UNIQUE (org_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_org_members_org_id ON organization_members(org_id);
CREATE INDEX IF NOT EXISTS idx_org_members_user_id ON organization_members(user_id);

-- ============================================================
-- 6. teams
--    Column source: 000009 (base), 000036 (deleted_at), 000047 (org_id + NOT NULL)
-- ============================================================
CREATE TABLE teams (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT UNIQUE NOT NULL,
    display_name    TEXT NOT NULL,
    description     TEXT,
    budget_limit    REAL NOT NULL DEFAULT 0,
    budget_period   TEXT NOT NULL DEFAULT 'monthly',
    rpm_limit       INTEGER NOT NULL DEFAULT 0,
    tpm_limit       INTEGER NOT NULL DEFAULT 0,
    status          INTEGER NOT NULL DEFAULT 1,
    org_id          INTEGER NOT NULL REFERENCES organizations(id),
    created_by_id   INTEGER NOT NULL REFERENCES users(id),
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at      TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at      TEXT
);

CREATE INDEX IF NOT EXISTS idx_teams_created_by_id ON teams(created_by_id);
CREATE INDEX IF NOT EXISTS idx_teams_deleted_at ON teams(deleted_at);
CREATE INDEX IF NOT EXISTS idx_teams_org_id ON teams(org_id);

-- ============================================================
-- 7. team_members
--    Column source: 000009 (base), 000036 (deleted_at)
-- ============================================================
CREATE TABLE team_members (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    team_id    INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL DEFAULT 'member',
    joined_at  TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at TEXT,
    UNIQUE (team_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_team_members_user_id ON team_members(user_id);
CREATE INDEX IF NOT EXISTS idx_team_members_deleted_at ON team_members(deleted_at);

-- ============================================================
-- 8. role_permissions
--    Column source: 000012 (base)
-- ============================================================
CREATE TABLE role_permissions (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    role_id INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    action  TEXT NOT NULL,
    UNIQUE (role_id, action)
);

-- ============================================================
-- 9. providers
--    Column source: 000001 (base), 000003 (CHECK constraint — omitted for SQLite),
--                   000036 (deleted_at), 000047 (org_id)
-- ============================================================
CREATE TABLE providers (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT UNIQUE NOT NULL,
    display_name  TEXT NOT NULL,
    adapter_type  TEXT NOT NULL,
    base_url      TEXT NOT NULL,
    api_key       TEXT NOT NULL,
    extra_config  TEXT,
    status        INTEGER NOT NULL DEFAULT 1,
    org_id        INTEGER REFERENCES organizations(id),
    created_at    TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at    TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at    TEXT
);

CREATE INDEX IF NOT EXISTS idx_providers_deleted_at ON providers(deleted_at);
CREATE INDEX IF NOT EXISTS idx_providers_org_id ON providers(org_id);

-- ============================================================
-- 10. provider_models
--    Column source: 000001 (base), 000013 (routing_strategy),
--                   000014 (CHECK update — omitted for SQLite),
--                   000036 (deleted_at), 000047 (org_id)
--    Note: original UNIQUE(provider_id,model_name,provider_model) replaced by
--    partial unique index (000045) that only applies to non-deleted rows.
-- ============================================================
CREATE TABLE provider_models (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_id      INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    model_name       TEXT NOT NULL,
    provider_model   TEXT NOT NULL,
    weight           INTEGER NOT NULL DEFAULT 0,
    priority         INTEGER NOT NULL DEFAULT 1,
    status           INTEGER NOT NULL DEFAULT 1,
    max_context      INTEGER,
    input_price      REAL NOT NULL DEFAULT 0,
    output_price     REAL NOT NULL DEFAULT 0,
    routing_strategy TEXT NOT NULL DEFAULT 'weighted_random',
    extra_config     TEXT,
    org_id           INTEGER REFERENCES organizations(id),
    created_at       TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at       TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at       TEXT
);

-- Partial unique index: enforce uniqueness only on non-deleted rows
CREATE UNIQUE INDEX IF NOT EXISTS provider_models_active_unique
    ON provider_models(provider_id, model_name, provider_model) WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_provider_models_deleted_at ON provider_models(deleted_at);
CREATE INDEX IF NOT EXISTS idx_provider_models_model_status ON provider_models(model_name, status);

-- ============================================================
-- 11. api_keys
--    Column source: 000001 (base), 000009 (created_by_id, team_id), 000011 (max_budget, budget_period),
--                   000036 (deleted_at), 000046 (email), 000047 (org_id), 000052 (max_calls, call_period)
-- ============================================================
CREATE TABLE api_keys (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    name                TEXT NOT NULL,
    key_hash            TEXT UNIQUE NOT NULL,
    key_prefix          TEXT NOT NULL,
    status              INTEGER NOT NULL DEFAULT 1,
    allowed_models      TEXT,
    allowed_routes      TEXT,
    tpm_limit           INTEGER NOT NULL DEFAULT 0,
    rpm_limit           INTEGER NOT NULL DEFAULT 0,
    max_budget          REAL NOT NULL DEFAULT 0,
    budget_period       TEXT NOT NULL DEFAULT 'monthly',
    max_calls           INTEGER NOT NULL DEFAULT 0,
    call_period         TEXT NOT NULL DEFAULT 'daily',
    email               TEXT,
    created_by          TEXT NOT NULL DEFAULT 'admin',
    created_by_id       INTEGER REFERENCES users(id) ON DELETE SET NULL,
    team_id             INTEGER REFERENCES teams(id) ON DELETE SET NULL,
    org_id              INTEGER REFERENCES organizations(id),
    expires_at          TEXT,
    created_at          TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at          TEXT NOT NULL DEFAULT (datetime('now')),
    last_used_at        TEXT,
    deleted_at          TEXT
);

CREATE INDEX IF NOT EXISTS idx_api_keys_created_by_id ON api_keys(created_by_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_team_id ON api_keys(team_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_deleted_at ON api_keys(deleted_at);
CREATE INDEX IF NOT EXISTS idx_api_keys_org_id ON api_keys(org_id);

-- ============================================================
-- 12. api_key_hashes
--    Column source: 000007 (base), 000008 (indexes), 000041 (hash_algo)
-- ============================================================
CREATE TABLE api_key_hashes (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    api_key_id  INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    key_hash    TEXT NOT NULL,
    key_prefix  TEXT NOT NULL,
    hash_algo   TEXT NOT NULL DEFAULT 'sha256',
    is_primary  INTEGER NOT NULL DEFAULT 1,
    grace_until TEXT,
    created_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_api_key_hashes_key_hash ON api_key_hashes(key_hash);
CREATE INDEX IF NOT EXISTS idx_api_key_hashes_api_key_id ON api_key_hashes(api_key_id);
CREATE INDEX IF NOT EXISTS idx_api_key_hashes_grace_until ON api_key_hashes(grace_until) WHERE grace_until IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_api_key_hashes_one_primary ON api_key_hashes(api_key_id) WHERE is_primary = 1;

-- ============================================================
-- 13. usage_logs
--    Column source: 000001 (base), 000002 (user_message, model_response), 000005 (currency),
--                   000006 (cost precision — REAL in SQLite), 000009 (team_id),
--                   000015 (fallback_count), 000016 (retry_count),
--                   000019 (guardrail_triggered, guardrail_rule),
--                   000020 (cache_hit), 000034 (agent_type, security_events),
--                   000047 (org_id)
-- ============================================================
CREATE TABLE usage_logs (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id        TEXT NOT NULL,
    api_key_id        INTEGER REFERENCES api_keys(id) ON DELETE SET NULL,
    provider_id       INTEGER REFERENCES providers(id) ON DELETE SET NULL,
    route_type        TEXT NOT NULL,
    model_requested   TEXT NOT NULL,
    model_used        TEXT NOT NULL,
    input_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens     INTEGER NOT NULL DEFAULT 0,
    cost              REAL NOT NULL DEFAULT 0,
    latency_ms        INTEGER NOT NULL DEFAULT 0,
    first_token_ms    INTEGER,
    status_code       INTEGER NOT NULL,
    error_type        TEXT,
    currency          TEXT NOT NULL DEFAULT 'CNY',
    team_id           INTEGER REFERENCES teams(id) ON DELETE SET NULL,
    user_message      TEXT,
    model_response    TEXT,
    fallback_count    INTEGER NOT NULL DEFAULT 0,
    retry_count       INTEGER NOT NULL DEFAULT 0,
    guardrail_triggered INTEGER DEFAULT 0,
    guardrail_rule    TEXT,
    cache_hit         INTEGER NOT NULL DEFAULT 0,
    agent_type        TEXT,
    security_events   TEXT DEFAULT '[]',
    org_id            INTEGER REFERENCES organizations(id),
    reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    session_id        TEXT,
    created_at        TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_usage_logs_api_key_id ON usage_logs(api_key_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_provider_id ON usage_logs(provider_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_created_at ON usage_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_usage_logs_model_requested ON usage_logs(model_requested);
CREATE INDEX IF NOT EXISTS idx_usage_logs_currency ON usage_logs(currency);
CREATE INDEX IF NOT EXISTS idx_usage_logs_team_id ON usage_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_fallback ON usage_logs(fallback_count) WHERE fallback_count > 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_retry ON usage_logs(retry_count) WHERE retry_count > 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_guardrail ON usage_logs(guardrail_triggered) WHERE guardrail_triggered = 1;
CREATE INDEX IF NOT EXISTS idx_usage_logs_cache_hit ON usage_logs(cache_hit) WHERE cache_hit = 1;
CREATE INDEX IF NOT EXISTS idx_usage_logs_session_id ON usage_logs(session_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_agent_type ON usage_logs(agent_type) WHERE agent_type IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_usage_logs_org_id ON usage_logs(org_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_status_code ON usage_logs(status_code);
CREATE INDEX IF NOT EXISTS idx_usage_logs_error_type ON usage_logs(error_type) WHERE error_type IS NOT NULL;

-- ============================================================
-- 14. guardrail_rules
--    Column source: 000018 (base), 000047 (org_id)
-- ============================================================
CREATE TABLE guardrail_rules (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL,
    type       TEXT NOT NULL,
    direction  TEXT NOT NULL,
    enabled    INTEGER DEFAULT 1,
    config     TEXT NOT NULL,
    severity   TEXT DEFAULT 'medium',
    action     TEXT DEFAULT 'block',
    model_filter TEXT,
    org_id     INTEGER,
    created_at TEXT DEFAULT (datetime('now')),
    updated_at TEXT DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_guardrail_rules_type ON guardrail_rules(type);
CREATE INDEX IF NOT EXISTS idx_guardrail_rules_enabled ON guardrail_rules(enabled) WHERE enabled = 1;

-- ============================================================
-- 15. guardrail_alert_rules
--    Column source: 000026 (base), 000028 (TIMESTAMPTZ fix — already TEXT in SQLite),
--                   000047 (org_id)
-- ============================================================
CREATE TABLE guardrail_alert_rules (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id           INTEGER NOT NULL REFERENCES guardrail_rules(id) ON DELETE CASCADE,
    team_id           INTEGER,
    channels          TEXT NOT NULL DEFAULT '[]',
    cooldown_minutes  INTEGER NOT NULL DEFAULT 5,
    enabled           INTEGER NOT NULL DEFAULT 1,
    last_triggered_at TEXT,
    org_id            INTEGER,
    created_at        TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at        TEXT NOT NULL DEFAULT (datetime('now')),
    UNIQUE (rule_id)
);

CREATE INDEX IF NOT EXISTS idx_alert_rules_team_id ON guardrail_alert_rules(team_id);

-- ============================================================
-- 16. guardrail_alert_logs
--    Column source: 000026 (base), 000028 (TIMESTAMPTZ fix), 000029 (indexes),
--                   000034 (agent_type), 000047 (org_id)
-- ============================================================
CREATE TABLE guardrail_alert_logs (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id         INTEGER NOT NULL,
    alert_rule_id   INTEGER,
    rule_name       TEXT,
    engine_type     TEXT,
    severity        TEXT,
    action          TEXT,
    direction       TEXT,
    reason          TEXT,
    model           TEXT,
    content_preview TEXT,
    api_key_id      INTEGER,
    team_id         INTEGER,
    channels        TEXT,
    status          TEXT,
    agent_type      TEXT,
    org_id          INTEGER,
    created_at      TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_alert_logs_rule_id ON guardrail_alert_logs(rule_id);
CREATE INDEX IF NOT EXISTS idx_alert_logs_created_at ON guardrail_alert_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_alert_logs_team_id ON guardrail_alert_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_alert_logs_severity ON guardrail_alert_logs(severity);
CREATE INDEX IF NOT EXISTS idx_alert_logs_action ON guardrail_alert_logs(action);

-- ============================================================
-- 17. budget_alerts
--    Column source: 000011 (base), 000036 (deleted_at), 000047 (org_id)
-- ============================================================
CREATE TABLE budget_alerts (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    team_id          INTEGER REFERENCES teams(id) ON DELETE CASCADE,
    key_id           INTEGER REFERENCES api_keys(id) ON DELETE CASCADE,
    org_id           INTEGER,
    threshold_pct    INTEGER NOT NULL,
    webhook_url      TEXT NOT NULL,
    last_triggered_at TEXT,
    created_at       TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at       TEXT
);

CREATE INDEX IF NOT EXISTS idx_budget_alerts_team ON budget_alerts(team_id);
CREATE INDEX IF NOT EXISTS idx_budget_alerts_key ON budget_alerts(key_id);
CREATE INDEX IF NOT EXISTS idx_budget_alerts_deleted_at ON budget_alerts(deleted_at);

-- ============================================================
-- 18. budget_snapshots
--    Column source: 000011 (base), 000047 (org_id), 000048 (re-add)
-- ============================================================
CREATE TABLE budget_snapshots (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    target_type TEXT NOT NULL,
    target_id   INTEGER NOT NULL,
    period_key  TEXT NOT NULL,
    spent       REAL NOT NULL DEFAULT 0,
    budget      REAL NOT NULL DEFAULT 0,
    org_id      INTEGER,
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    UNIQUE (target_type, target_id, period_key)
);

CREATE INDEX IF NOT EXISTS idx_budget_snapshots_org_id ON budget_snapshots(org_id);

-- ============================================================
-- 19. budget_recommendations
--    Column source: 000030 (base), 000047 (org_id), 000048 (re-add)
-- ============================================================
CREATE TABLE budget_recommendations (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    target_type       TEXT NOT NULL,
    target_id         INTEGER NOT NULL,
    period            TEXT NOT NULL DEFAULT 'monthly',
    recommended_budget REAL NOT NULL,
    current_budget    REAL NOT NULL DEFAULT 0,
    avg_period_spend  REAL NOT NULL DEFAULT 0,
    growth_rate       REAL NOT NULL DEFAULT 0,
    confidence        REAL NOT NULL DEFAULT 0,
    reasoning         TEXT NOT NULL DEFAULT '',
    org_id            INTEGER,
    created_at        TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_budget_recs_target ON budget_recommendations(target_type, target_id);
CREATE INDEX IF NOT EXISTS idx_budget_recs_created ON budget_recommendations(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_budget_recommendations_org_id ON budget_recommendations(org_id);

-- ============================================================
-- 20. budget_requests
--    Column source: 000030 (base), 000047 (org_id), 000048 (re-add)
-- ============================================================
CREATE TABLE budget_requests (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    target_type        TEXT NOT NULL,
    target_id          INTEGER NOT NULL,
    period             TEXT NOT NULL DEFAULT 'monthly',
    current_budget     REAL NOT NULL DEFAULT 0,
    requested_budget   REAL NOT NULL,
    reason             TEXT NOT NULL DEFAULT '',
    recommendation_id  INTEGER,
    status             TEXT NOT NULL DEFAULT 'pending',
    created_by         INTEGER NOT NULL,
    reviewed_by        INTEGER,
    review_comment     TEXT NOT NULL DEFAULT '',
    reviewed_at        TEXT,
    org_id             INTEGER,
    created_at         TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at         TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_budget_reqs_target ON budget_requests(target_type, target_id);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_status ON budget_requests(status);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_creator ON budget_requests(created_by);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_reviewer ON budget_requests(reviewed_by);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_created ON budget_requests(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_budget_requests_org_id ON budget_requests(org_id);

-- ============================================================
-- 21. audit_logs
--    Column source: 000023 (base), 000024 (composite indexes), 000047 (org_id)
-- ============================================================
CREATE TABLE audit_logs (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id        INTEGER NOT NULL,
    username       TEXT NOT NULL,
    action         TEXT NOT NULL,
    resource_type  TEXT NOT NULL,
    resource_id    TEXT NOT NULL,
    resource_name  TEXT,
    detail         TEXT,
    ip_address     TEXT,
    user_agent     TEXT,
    status         TEXT NOT NULL DEFAULT 'success',
    org_id         INTEGER,
    created_at     TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_audit_logs_user_id ON audit_logs(user_id);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action ON audit_logs(action);
CREATE INDEX IF NOT EXISTS idx_audit_logs_resource ON audit_logs(resource_type, resource_id);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action_created ON audit_logs(action, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_resource_type_created ON audit_logs(resource_type, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_org_id ON audit_logs(org_id);

-- ============================================================
-- 22. insights
--    Column source: 000031 (base), 000047 (org_id), 000048 (re-add)
-- ============================================================
CREATE TABLE insights (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    period       TEXT NOT NULL DEFAULT 'monthly',
    period_key   TEXT NOT NULL,
    scope        TEXT NOT NULL DEFAULT 'global',
    scope_id     INTEGER NOT NULL DEFAULT 0,
    insight_type TEXT NOT NULL DEFAULT 'summary',
    title        TEXT NOT NULL DEFAULT '',
    content      TEXT NOT NULL,
    model_used   TEXT NOT NULL DEFAULT '',
    tokens_used  INTEGER NOT NULL DEFAULT 0,
    org_id       INTEGER,
    created_at   TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_insights_period ON insights(period_key DESC);
CREATE INDEX IF NOT EXISTS idx_insights_scope ON insights(scope, scope_id);
CREATE INDEX IF NOT EXISTS idx_insights_type ON insights(insight_type);
CREATE UNIQUE INDEX IF NOT EXISTS idx_insights_unique ON insights(period_key, scope, scope_id, insight_type);
CREATE INDEX IF NOT EXISTS idx_insights_org_id ON insights(org_id);

-- ============================================================
-- 23. optimization_actions
--    Column source: 000032 (base), 000047 (org_id), 000048 (re-add)
-- ============================================================
CREATE TABLE optimization_actions (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    action_type     TEXT NOT NULL,
    title           TEXT NOT NULL,
    description     TEXT NOT NULL,
    priority        TEXT NOT NULL DEFAULT 'medium',
    status          TEXT NOT NULL DEFAULT 'pending',
    payload         TEXT NOT NULL DEFAULT '{}',
    saving_estimate REAL DEFAULT 0,
    org_id          INTEGER,
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    applied_at      TEXT,
    applied_by      INTEGER,
    dismissed_at    TEXT,
    dismissed_by    INTEGER
);

CREATE INDEX IF NOT EXISTS idx_opt_actions_status ON optimization_actions(status);
CREATE INDEX IF NOT EXISTS idx_opt_actions_type ON optimization_actions(action_type);
CREATE INDEX IF NOT EXISTS idx_opt_actions_priority ON optimization_actions(priority);
CREATE INDEX IF NOT EXISTS idx_opt_actions_created ON optimization_actions(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_optimization_actions_org_id ON optimization_actions(org_id);

-- ============================================================
-- 24. agent_fingerprints
--    Column source: 000035 (base), 000047 (org_id)
-- ============================================================
CREATE TABLE agent_fingerprints (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL,
    source_type     TEXT NOT NULL DEFAULT 'header',
    source_field    TEXT NOT NULL DEFAULT '',
    pattern         TEXT NOT NULL,
    risk_level      TEXT NOT NULL DEFAULT 'medium',
    origin          TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'active',
    hit_count       INTEGER NOT NULL DEFAULT 0,
    last_hit_at     TEXT,
    discovered_from TEXT,
    org_id          INTEGER,
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_status ON agent_fingerprints(status);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_name ON agent_fingerprints(name);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_origin ON agent_fingerprints(origin);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_status_type ON agent_fingerprints(status, source_type, source_field);

-- Dedup index: prevents duplicate fingerprints by source+field+pattern.
-- PG version uses md5(pattern) to bound index size; SQLite handles TEXT indexes natively.
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_fingerprints_dedup
    ON agent_fingerprints(source_type, source_field, pattern);

-- ============================================================
-- 25. mcp_servers
--    Column source: 000038 (base), 000047 (not directly — added in 000048), 000048 (org_id)
--    CHECK constraints omitted for SQLite.
-- ============================================================
CREATE TABLE mcp_servers (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    name              TEXT NOT NULL UNIQUE,
    display_name      TEXT,
    description       TEXT,
    transport_type    TEXT NOT NULL,
    url               TEXT,
    stdio_config      TEXT,
    auth_type         TEXT DEFAULT 'none',
    auth_config       TEXT,
    custom_headers    TEXT DEFAULT '{}',
    status            INTEGER NOT NULL DEFAULT 1,
    health_status     INTEGER NOT NULL DEFAULT 0,
    last_health_check TEXT,
    tool_count        INTEGER DEFAULT 0,
    enabled           INTEGER DEFAULT 1,
    tier_required     TEXT DEFAULT 'community',
    created_by        INTEGER,
    org_id            INTEGER,
    created_at        TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at        TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at        TEXT
);

CREATE INDEX IF NOT EXISTS idx_mcp_servers_status ON mcp_servers(status);
CREATE INDEX IF NOT EXISTS idx_mcp_servers_enabled ON mcp_servers(enabled);
CREATE INDEX IF NOT EXISTS idx_mcp_servers_deleted ON mcp_servers(deleted_at);
CREATE INDEX IF NOT EXISTS idx_mcp_servers_org_id ON mcp_servers(org_id);

-- ============================================================
-- 26. mcp_server_permissions
--    Column source: 000038 (base)
-- ============================================================
CREATE TABLE mcp_server_permissions (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id      INTEGER NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    principal_type TEXT NOT NULL,
    principal_id   INTEGER NOT NULL,
    allow_tools    TEXT DEFAULT '["*"]',
    deny_tools     TEXT DEFAULT '[]',
    created_at     TEXT NOT NULL DEFAULT (datetime('now')),
    UNIQUE (server_id, principal_type, principal_id)
);

CREATE INDEX IF NOT EXISTS idx_mcp_perm_principal ON mcp_server_permissions(principal_type, principal_id);

-- ============================================================
-- 27. mcp_tool_call_logs
--    Column source: 000038 (base, partition parent — becomes plain table in SQLite),
--                   000048 (org_id)
--    Note: PG uses PARTITION BY RANGE with monthly partitions + default partition.
--    SQLite: single plain table. Composite PK (id, created_at) retained.
-- ============================================================
CREATE TABLE mcp_tool_call_logs (
    id           INTEGER,
    request_id   TEXT,
    server_id    INTEGER,
    server_name  TEXT,
    tool_name    TEXT,
    method       TEXT,
    input_size   INTEGER DEFAULT 0,
    output_size  INTEGER DEFAULT 0,
    duration     INTEGER DEFAULT 0,
    status       INTEGER NOT NULL,
    error_code   INTEGER,
    error_msg    TEXT,
    api_key_id   INTEGER,
    user_id      INTEGER,
    team_id      INTEGER,
    blocked_by   TEXT,
    org_id       INTEGER,
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (id, created_at)
);

CREATE INDEX IF NOT EXISTS idx_mcp_logs_server ON mcp_tool_call_logs(server_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_key ON mcp_tool_call_logs(api_key_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_team ON mcp_tool_call_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_time ON mcp_tool_call_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_org_id ON mcp_tool_call_logs(org_id);

-- ============================================================
-- 28. mcp_tool_call_logs_archive
--    Archive table for aged-out MCP tool call logs.
--    Not in PG migrations — defined in the multi-database design doc.
-- ============================================================
CREATE TABLE mcp_tool_call_logs_archive (
    id           INTEGER PRIMARY KEY,
    request_id   TEXT,
    server_id    INTEGER,
    server_name  TEXT,
    tool_name    TEXT,
    method       TEXT,
    input_size   INTEGER DEFAULT 0,
    output_size  INTEGER DEFAULT 0,
    duration     INTEGER DEFAULT 0,
    status       INTEGER NOT NULL,
    error_code   INTEGER,
    error_msg    TEXT,
    api_key_id   INTEGER,
    user_id      INTEGER,
    team_id      INTEGER,
    blocked_by   TEXT,
    created_at   TEXT NOT NULL DEFAULT (datetime('now'))
);

-- ============================================================
-- 29. datalens_hourly_metrics — DataLens hourly pre-aggregation
--    Column source: 000056 (base), 000058 (agg_type widen)
--    Note: PG COALESCE unique index omitted; SQLite handles TEXT
--    indexes natively, but expression indexes with COALESCE are
--    not straightforward for UPSERT. Use regular indexes instead.
-- ============================================================
CREATE TABLE datalens_hourly_metrics (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id          INTEGER NOT NULL,
    agg_level       TEXT NOT NULL,
    team_id         INTEGER,
    api_key_id      INTEGER,
    provider_id     INTEGER,
    model_name      TEXT,
    route_type      TEXT,
    status_group    INTEGER NOT NULL DEFAULT 200,
    hour_bucket     TEXT NOT NULL,

    request_count       INTEGER NOT NULL DEFAULT 0,
    input_tokens        INTEGER NOT NULL DEFAULT 0,
    output_tokens       INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
    total_cost          REAL    NOT NULL DEFAULT 0,
    total_latency_ms    INTEGER NOT NULL DEFAULT 0,
    min_latency_ms      INTEGER NOT NULL DEFAULT 0,
    max_latency_ms      INTEGER NOT NULL DEFAULT 0,
    latency_samples     INTEGER NOT NULL DEFAULT 0,
    first_token_samples INTEGER NOT NULL DEFAULT 0,
    total_first_token_ms INTEGER NOT NULL DEFAULT 0,
    error_count         INTEGER NOT NULL DEFAULT 0,
    fallback_count      INTEGER NOT NULL DEFAULT 0,
    retry_count         INTEGER NOT NULL DEFAULT 0,
    guardrail_blocks    INTEGER NOT NULL DEFAULT 0,
    cache_hits          INTEGER NOT NULL DEFAULT 0,
    distinct_sessions   INTEGER NOT NULL DEFAULT 0,
    distinct_keys       INTEGER NOT NULL DEFAULT 0,

    latency_bucket_50   INTEGER NOT NULL DEFAULT 0,
    latency_bucket_100  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_200  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_500  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_1000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_2000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_5000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_slow INTEGER NOT NULL DEFAULT 0,

    created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_dhm_org_hour      ON datalens_hourly_metrics (org_id, hour_bucket);
CREATE INDEX IF NOT EXISTS idx_dhm_level_hour    ON datalens_hourly_metrics (org_id, agg_level, hour_bucket);
CREATE INDEX IF NOT EXISTS idx_dhm_model_hour    ON datalens_hourly_metrics (org_id, model_name, hour_bucket)
    WHERE model_name IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dhm_team_hour     ON datalens_hourly_metrics (org_id, team_id, hour_bucket)
    WHERE team_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dhm_key_hour      ON datalens_hourly_metrics (org_id, api_key_id, hour_bucket)
    WHERE api_key_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dhm_provider_hour ON datalens_hourly_metrics (org_id, provider_id, hour_bucket)
    WHERE provider_id IS NOT NULL;

-- ============================================================
-- 30. datalens_daily_metrics — DataLens daily pre-aggregation
--    Column source: 000056 (base)
-- ============================================================
CREATE TABLE datalens_daily_metrics (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id          INTEGER NOT NULL,
    agg_level       TEXT NOT NULL,
    team_id         INTEGER,
    api_key_id      INTEGER,
    provider_id     INTEGER,
    model_name      TEXT,
    route_type      TEXT,
    status_group    INTEGER NOT NULL DEFAULT 200,
    day_bucket      TEXT NOT NULL,

    request_count       INTEGER NOT NULL DEFAULT 0,
    input_tokens        INTEGER NOT NULL DEFAULT 0,
    output_tokens       INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
    total_cost          REAL    NOT NULL DEFAULT 0,
    total_latency_ms    INTEGER NOT NULL DEFAULT 0,
    min_latency_ms      INTEGER NOT NULL DEFAULT 0,
    max_latency_ms      INTEGER NOT NULL DEFAULT 0,
    latency_samples     INTEGER NOT NULL DEFAULT 0,
    first_token_samples INTEGER NOT NULL DEFAULT 0,
    total_first_token_ms INTEGER NOT NULL DEFAULT 0,
    error_count         INTEGER NOT NULL DEFAULT 0,
    fallback_count      INTEGER NOT NULL DEFAULT 0,
    retry_count         INTEGER NOT NULL DEFAULT 0,
    guardrail_blocks    INTEGER NOT NULL DEFAULT 0,
    cache_hits          INTEGER NOT NULL DEFAULT 0,
    distinct_sessions   INTEGER NOT NULL DEFAULT 0,
    distinct_keys       INTEGER NOT NULL DEFAULT 0,

    latency_bucket_50   INTEGER NOT NULL DEFAULT 0,
    latency_bucket_100  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_200  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_500  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_1000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_2000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_5000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_slow INTEGER NOT NULL DEFAULT 0,

    created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_ddm_org_day ON datalens_daily_metrics (org_id, day_bucket);

-- ============================================================
-- 31. datalens_agg_status — DataLens aggregation health status
--    Column source: 000056 (base), 000058 (agg_type VARCHAR(32))
-- ============================================================
CREATE TABLE datalens_agg_status (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    agg_level       TEXT NOT NULL,
    agg_type        TEXT NOT NULL,
    last_success_at TEXT NOT NULL,
    last_duration_ms INTEGER NOT NULL DEFAULT 0,
    rows_affected   INTEGER NOT NULL DEFAULT 0,
    error_message   TEXT,
    updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_das_level_type ON datalens_agg_status (agg_level, agg_type);

-- ============================================================
-- 32. datalens_reports — DataLens saved report configurations
--    Column source: 000056 (base)
-- ============================================================
CREATE TABLE datalens_reports (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id      INTEGER NOT NULL,
    user_id     INTEGER NOT NULL,
    name        TEXT NOT NULL,
    description TEXT,
    type        TEXT NOT NULL DEFAULT 'custom',
    template_id TEXT,
    scope       TEXT NOT NULL DEFAULT 'private',
    config      TEXT NOT NULL,
    is_pinned   INTEGER NOT NULL DEFAULT 0,
    version     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at  TEXT
);

CREATE INDEX IF NOT EXISTS idx_dr_org_user ON datalens_reports (org_id, user_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_dr_template ON datalens_reports (org_id, template_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_dr_deleted  ON datalens_reports (deleted_at) WHERE deleted_at IS NOT NULL;

-- ============================================================
-- 33. datalens_schedules — DataLens automated report schedules (Enterprise)
--    Column source: 000056 (base)
-- ============================================================
CREATE TABLE datalens_schedules (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id      INTEGER NOT NULL,
    user_id     INTEGER NOT NULL,
    team_id     INTEGER,
    name        TEXT NOT NULL,
    report_id   INTEGER NOT NULL,
    cron        TEXT NOT NULL,
    timezone    TEXT NOT NULL DEFAULT 'Asia/Shanghai',
    channels    TEXT NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1,
    last_run_at TEXT,
    next_run_at TEXT,
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now')),
    deleted_at  TEXT
);

CREATE INDEX IF NOT EXISTS idx_ds_org ON datalens_schedules (org_id, enabled, next_run_at) WHERE deleted_at IS NULL;

-- ============================================================
-- 34. datalens_partition_marker — DataLens partition migration tracking
--    Column source: 000057 (base)
-- ============================================================
CREATE TABLE datalens_partition_marker (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    partitioned  INTEGER NOT NULL DEFAULT 0,
    migrated_at  TEXT,
    note         TEXT
);

INSERT INTO datalens_partition_marker (partitioned, note) VALUES (0, 'Partition migration pending. Run: crosslink migrate-partition');

-- Error classification rules (global, platform-level config for failover precision)
CREATE TABLE error_classification_rules (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    match_field    VARCHAR(16) NOT NULL,
    pattern        VARCHAR(128) NOT NULL,
    classification VARCHAR(16) NOT NULL DEFAULT 'quota',
    provider_type  VARCHAR(32),
    scope          VARCHAR(16) NOT NULL DEFAULT 'account',
    priority       INTEGER NOT NULL DEFAULT 100,
    enabled        INTEGER NOT NULL DEFAULT 1,
    created_at     TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at     TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_error_rules_enabled ON error_classification_rules(enabled);

INSERT INTO error_classification_rules (match_field, pattern, provider_type, scope) VALUES
    ('code', 'insufficient_quota',         'openai_compatible', 'account'),
    ('code', 'quota_exceeded',             'openai_compatible', 'account'),
    ('code', 'billing_hard_limit_reached', 'openai_compatible', 'account'),
    ('type', 'model_deprecated',           'openai_compatible', 'model'),
    ('type', 'billing_disabled',           'anthropic',         'account'),
    ('status', '402',                      NULL,                'account');

-- Capability routing: user-defined capability groups mapping model names to capabilities.
CREATE TABLE IF NOT EXISTS capabilities (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id      INTEGER     NOT NULL DEFAULT 0,
    name        TEXT        NOT NULL,
    modality    TEXT        NOT NULL DEFAULT 'text',
    status      INTEGER     NOT NULL DEFAULT 1,
    created_at  DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX uq_capabilities_org_name ON capabilities (org_id, name);

CREATE TABLE IF NOT EXISTS capability_members (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    capability_id  INTEGER     NOT NULL REFERENCES capabilities(id) ON DELETE CASCADE,
    model_name     TEXT        NOT NULL,
    quality_score  INTEGER     NOT NULL DEFAULT 0,
    status         INTEGER     NOT NULL DEFAULT 1,
    created_at     DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at     DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX uq_cm_cap_model ON capability_members (capability_id, model_name);
CREATE INDEX idx_cm_capability ON capability_members (capability_id);
CREATE INDEX idx_cm_quality ON capability_members (capability_id, quality_score DESC);
-- Add AllowedIPs field to APIKey: JSON array of IP/CIDR strings; null/empty = no binding.
ALTER TABLE api_keys ADD COLUMN allowed_ips TEXT;
-- Partial-coverage observability (round 10): mark usage rows whose guardrail
-- check only inspected the content prefix (>500K runes, oversize=truncate).
ALTER TABLE usage_logs ADD COLUMN guardrail_truncated INTEGER NOT NULL DEFAULT 0;
-- M3-A: rule versioning (2026-10-13). See postgres/000080 for the design.
ALTER TABLE guardrail_rules ADD COLUMN version INTEGER NOT NULL DEFAULT 1;

CREATE TABLE guardrail_rule_versions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id INTEGER NOT NULL,
    version INTEGER NOT NULL,
    org_id INTEGER,
    name TEXT NOT NULL,
    type TEXT NOT NULL,
    direction TEXT NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT 1,
    config TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'medium',
    action TEXT NOT NULL DEFAULT 'block',
    model_filter TEXT,
    change_kind TEXT NOT NULL,
    actor TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (rule_id, version)
);
CREATE INDEX idx_rule_versions_rule ON guardrail_rule_versions(rule_id);

INSERT INTO guardrail_rule_versions
    (rule_id, version, org_id, name, type, direction, enabled, config, severity, action, model_filter, change_kind, actor)
SELECT id, 1, org_id, name, type, direction, enabled, config, severity, action, model_filter, 'migrate', 'migration'
FROM guardrail_rules
WHERE NOT EXISTS (
    SELECT 1 FROM guardrail_rule_versions h WHERE h.rule_id = guardrail_rules.id
);

ALTER TABLE guardrail_alert_logs ADD COLUMN rule_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE guardrail_alert_logs ADD COLUMN matched TEXT;
-- 内容合规（商业版）：合规事件表与权限种子（SQLite 方言）。
CREATE TABLE IF NOT EXISTS compliance_incidents (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER,
    rule_id INTEGER NOT NULL DEFAULT 0,
    rule_version INTEGER NOT NULL DEFAULT 0,
    direction TEXT NOT NULL,
    action_taken TEXT NOT NULL,
    status TEXT NOT NULL,
    categories TEXT NOT NULL DEFAULT '[]',
    max_risk_level TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    content_sha256 TEXT NOT NULL DEFAULT '',
    content_excerpt TEXT NOT NULL DEFAULT '',
    engine_error TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    api_key_id INTEGER NOT NULL DEFAULT 0,
    team_id INTEGER NOT NULL DEFAULT 0,
    reviewer_id INTEGER NOT NULL DEFAULT 0,
    reviewer_name TEXT NOT NULL DEFAULT '',
    review_note TEXT NOT NULL DEFAULT '',
    reviewed_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_compliance_incidents_org ON compliance_incidents(org_id, created_at);
CREATE INDEX IF NOT EXISTS idx_compliance_incidents_status ON compliance_incidents(status, created_at);

INSERT OR IGNORE INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'compliance:policy'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'compliance:check'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'compliance:logs'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'compliance:review'),
    ((SELECT id FROM roles WHERE name = 'member'), 'compliance:check'),
    ((SELECT id FROM roles WHERE name = 'member'), 'compliance:logs'),
    ((SELECT id FROM roles WHERE name = 'viewer'), 'compliance:logs');
-- 旁路检测服务（crosslink-guard，设计 DD-5/DD-6）：接入凭证、事件留存、trace 元数据（SQLite 方言）。
-- guard_events 只存脱敏摘要（SanitizePreview）与 SHA-256 哈希，不存原文。
CREATE TABLE IF NOT EXISTS guard_ingest_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    token_hash TEXT NOT NULL,
    key_prefix TEXT NOT NULL DEFAULT '',
    hash_algo TEXT NOT NULL DEFAULT 'sha256',
    status INTEGER NOT NULL DEFAULT 1,
    last_used_at DATETIME,
    revoked_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_guard_ingest_tokens_hash ON guard_ingest_tokens(token_hash);
CREATE INDEX IF NOT EXISTS idx_guard_ingest_tokens_org ON guard_ingest_tokens(org_id);

CREATE TABLE IF NOT EXISTS guard_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    trace_id TEXT NOT NULL DEFAULT '',
    org_id INTEGER NOT NULL DEFAULT 0,
    rule_id INTEGER NOT NULL DEFAULT 0,
    rule_version INTEGER NOT NULL DEFAULT 0,
    engine_type TEXT NOT NULL DEFAULT '',
    direction TEXT NOT NULL,
    action TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    content_preview TEXT NOT NULL DEFAULT '',
    content_sha256 TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    metadata TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_guard_events_org ON guard_events(org_id, created_at);
CREATE INDEX IF NOT EXISTS idx_guard_events_trace ON guard_events(trace_id);

CREATE TABLE IF NOT EXISTS guard_traces (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    trace_id TEXT NOT NULL,
    org_id INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'open',
    verdict TEXT NOT NULL DEFAULT 'pending',
    request_at DATETIME,
    response_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_guard_traces_org_trace ON guard_traces(org_id, trace_id);
CREATE INDEX IF NOT EXISTS idx_guard_traces_org_created ON guard_traces(org_id, created_at);
-- 修复：guardrail_rules.created_at/updated_at 在 sqlite 压缩基线（000001）里
-- 声明为 TEXT。glebarez 驱动按列声明类型决定转换：TEXT 列读出 string，无法
-- 扫描进 time.Time —— GuardrailService.LoadRules 全行扫描直接失败，sqlite
-- 部署的护栏因此静默失效（检测链 fail-open 放行，规则形同虚设）。
--
-- 重建两列为 DATETIME 声明；存量值经 datetime() 规范化为 UTC 文本（原值即
-- datetime('now') 默认，语义不变）。mysql 基线为 DATETIME(3)、postgres 为
-- TIMESTAMPTZ，本就是正确类型，无需对应迁移（三方言链已分歧，按各自链尾
-- 追加，见 docs/design/bypass-guard-service.md DD-6）。
CREATE TABLE guardrail_rules_rebuild (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL,
    type       TEXT NOT NULL,
    direction  TEXT NOT NULL,
    enabled    INTEGER DEFAULT 1,
    config     TEXT NOT NULL,
    severity   TEXT DEFAULT 'medium',
    action     TEXT DEFAULT 'block',
    model_filter TEXT,
    org_id     INTEGER,
    version    INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME,
    updated_at DATETIME
);
INSERT INTO guardrail_rules_rebuild (id, name, type, direction, enabled, config, severity, action, model_filter, org_id, version, created_at, updated_at)
SELECT id, name, type, direction, enabled, config, severity, action, model_filter, org_id, version,
       datetime(created_at), datetime(updated_at)
FROM guardrail_rules;
DROP TABLE guardrail_rules;
ALTER TABLE guardrail_rules_rebuild RENAME TO guardrail_rules;
CREATE INDEX IF NOT EXISTS idx_guardrail_rules_type ON guardrail_rules(type);
CREATE INDEX IF NOT EXISTS idx_guardrail_rules_enabled ON guardrail_rules(enabled) WHERE enabled = 1;
-- Agent 工具集画像(Agent Toolset Profiling,Pro 及以上;设计 docs/design/agent-toolset.md)(SQLite 方言)。
-- profiles:按 (api_key_id, tool_name) 的工具现状;events:变化史(first_seen / definition_changed)。
-- 隐私边界:永不存原始 schema JSON,仅名称、截断描述、sha256 与字节数。
CREATE TABLE IF NOT EXISTS agent_toolset_profiles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER NOT NULL DEFAULT 0,
    team_id INTEGER,
    api_key_id INTEGER NOT NULL,
    tool_name TEXT NOT NULL,
    description TEXT,
    schema_sha256 TEXT NOT NULL DEFAULT '',
    schema_bytes INTEGER NOT NULL DEFAULT 0,
    definition_version INTEGER NOT NULL DEFAULT 1,
    declared_count INTEGER NOT NULL DEFAULT 0,
    invoked_count INTEGER NOT NULL DEFAULT 0,
    first_seen_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_declared_at DATETIME,
    last_invoked_at DATETIME,
    last_seen_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_source TEXT NOT NULL DEFAULT 'proxy',
    last_model TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_agent_toolset_profiles_key ON agent_toolset_profiles(api_key_id, tool_name);
CREATE INDEX IF NOT EXISTS idx_agent_toolset_profiles_org ON agent_toolset_profiles(org_id);
CREATE INDEX IF NOT EXISTS idx_agent_toolset_profiles_team ON agent_toolset_profiles(team_id);

CREATE TABLE IF NOT EXISTS agent_toolset_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER NOT NULL DEFAULT 0,
    api_key_id INTEGER NOT NULL,
    tool_name TEXT NOT NULL,
    event_type TEXT NOT NULL,
    old_schema_sha256 TEXT NOT NULL DEFAULT '',
    new_schema_sha256 TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL DEFAULT 'proxy',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_agent_toolset_events_org ON agent_toolset_events(org_id, created_at);
CREATE INDEX IF NOT EXISTS idx_agent_toolset_events_key ON agent_toolset_events(api_key_id, created_at);

-- RBAC:工具集查询动作(只读;采集与查询端点在商业 overlay,tier 动作为 Pro 档)。
INSERT OR IGNORE INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'toolset:list'),
    ((SELECT id FROM roles WHERE name = 'member'), 'toolset:list'),
    ((SELECT id FROM roles WHERE name = 'viewer'), 'toolset:list');
-- SQLite only: rebuild every table whose timestamp columns are declared TEXT
-- into fresh tables with DATETIME declarations. The glebarez driver maps
-- columns by DECLARED type — TEXT comes back as string, DATETIME as time.Time —
-- so a TEXT created_at breaks GORM full-row scans of time.Time models after a
-- restart (scan error: unsupported type string → time.Time). Values are copied
-- through datetime() so surviving rows land in a single canonical format.
-- Follows the 000012_guardrail_rules_datetime rebuild pattern, generalized.
--
-- This file must run with FK enforcement suspended: DROP TABLE on a referenced
-- parent table does an implicit DELETE that trips the FK violation counter even
-- though the replacement table takes the name and rows back before COMMIT, so
-- the commit fails. The runner detects the pragma below (a no-op inside the
-- wrapping transaction, kept as documentation) and executes it — and the
-- matching re-enable at the end — outside the transaction.
PRAGMA foreign_keys = OFF;

-- ==== agent_fingerprints ====
CREATE TABLE agent_fingerprints_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL,
    source_type     TEXT NOT NULL DEFAULT 'header',
    source_field    TEXT NOT NULL DEFAULT '',
    pattern         TEXT NOT NULL,
    risk_level      TEXT NOT NULL DEFAULT 'medium',
    origin          TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'active',
    hit_count       INTEGER NOT NULL DEFAULT 0,
    last_hit_at DATETIME,
    discovered_from TEXT,
    org_id          INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO agent_fingerprints_rebuild ("id", "name", "source_type", "source_field", "pattern", "risk_level", "origin", "status", "hit_count", "last_hit_at", "discovered_from", "org_id", "created_at", "updated_at")
SELECT "id", "name", "source_type", "source_field", "pattern", "risk_level", "origin", "status", "hit_count", datetime("last_hit_at"), "discovered_from", "org_id", datetime("created_at"), datetime("updated_at")
FROM agent_fingerprints;
DROP TABLE agent_fingerprints;
ALTER TABLE agent_fingerprints_rebuild RENAME TO agent_fingerprints;
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_fingerprints_dedup
    ON agent_fingerprints(source_type, source_field, pattern);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_name ON agent_fingerprints(name);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_origin ON agent_fingerprints(origin);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_status ON agent_fingerprints(status);
CREATE INDEX IF NOT EXISTS idx_agent_fingerprints_status_type ON agent_fingerprints(status, source_type, source_field);

-- ==== api_key_hashes ====
CREATE TABLE api_key_hashes_rebuild (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    api_key_id  INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    key_hash    TEXT NOT NULL,
    key_prefix  TEXT NOT NULL,
    hash_algo   TEXT NOT NULL DEFAULT 'sha256',
    is_primary  INTEGER NOT NULL DEFAULT 1,
    grace_until DATETIME,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO api_key_hashes_rebuild ("id", "api_key_id", "key_hash", "key_prefix", "hash_algo", "is_primary", "grace_until", "created_at")
SELECT "id", "api_key_id", "key_hash", "key_prefix", "hash_algo", "is_primary", datetime("grace_until"), datetime("created_at")
FROM api_key_hashes;
DROP TABLE api_key_hashes;
ALTER TABLE api_key_hashes_rebuild RENAME TO api_key_hashes;
CREATE INDEX IF NOT EXISTS idx_api_key_hashes_api_key_id ON api_key_hashes(api_key_id);
CREATE INDEX IF NOT EXISTS idx_api_key_hashes_grace_until ON api_key_hashes(grace_until) WHERE grace_until IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_api_key_hashes_key_hash ON api_key_hashes(key_hash);
CREATE UNIQUE INDEX IF NOT EXISTS idx_api_key_hashes_one_primary ON api_key_hashes(api_key_id) WHERE is_primary = 1;

-- ==== api_keys ====
CREATE TABLE api_keys_rebuild (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    name                TEXT NOT NULL,
    key_hash            TEXT UNIQUE NOT NULL,
    key_prefix          TEXT NOT NULL,
    status              INTEGER NOT NULL DEFAULT 1,
    allowed_models      TEXT,
    allowed_routes      TEXT,
    tpm_limit           INTEGER NOT NULL DEFAULT 0,
    rpm_limit           INTEGER NOT NULL DEFAULT 0,
    max_budget          REAL NOT NULL DEFAULT 0,
    budget_period       TEXT NOT NULL DEFAULT 'monthly',
    max_calls           INTEGER NOT NULL DEFAULT 0,
    call_period         TEXT NOT NULL DEFAULT 'daily',
    email               TEXT,
    created_by          TEXT NOT NULL DEFAULT 'admin',
    created_by_id       INTEGER REFERENCES users(id) ON DELETE SET NULL,
    team_id             INTEGER REFERENCES teams(id) ON DELETE SET NULL,
    org_id              INTEGER REFERENCES organizations(id),
    expires_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    last_used_at DATETIME,
    deleted_at DATETIME
, allowed_ips TEXT, key_source TEXT NOT NULL DEFAULT 'native', source_vendor TEXT NOT NULL DEFAULT '', price_multiplier DECIMAL(6,4) NOT NULL DEFAULT 1.0);
INSERT INTO api_keys_rebuild ("id", "name", "key_hash", "key_prefix", "status", "allowed_models", "allowed_routes", "tpm_limit", "rpm_limit", "max_budget", "budget_period", "max_calls", "call_period", "email", "created_by", "created_by_id", "team_id", "org_id", "expires_at", "created_at", "updated_at", "last_used_at", "deleted_at", "allowed_ips", "key_source", "source_vendor", "price_multiplier")
SELECT "id", "name", "key_hash", "key_prefix", "status", "allowed_models", "allowed_routes", "tpm_limit", "rpm_limit", "max_budget", "budget_period", "max_calls", "call_period", "email", "created_by", "created_by_id", "team_id", "org_id", datetime("expires_at"), datetime("created_at"), datetime("updated_at"), datetime("last_used_at"), datetime("deleted_at"), "allowed_ips", "key_source", "source_vendor", "price_multiplier"
FROM api_keys;
DROP TABLE api_keys;
ALTER TABLE api_keys_rebuild RENAME TO api_keys;
CREATE INDEX IF NOT EXISTS idx_api_keys_created_by_id ON api_keys(created_by_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_deleted_at ON api_keys(deleted_at);
CREATE INDEX IF NOT EXISTS idx_api_keys_org_id ON api_keys(org_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_team_id ON api_keys(team_id);

-- ==== audit_logs ====
CREATE TABLE audit_logs_rebuild (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id        INTEGER NOT NULL,
    username       TEXT NOT NULL,
    action         TEXT NOT NULL,
    resource_type  TEXT NOT NULL,
    resource_id    TEXT NOT NULL,
    resource_name  TEXT,
    detail         TEXT,
    ip_address     TEXT,
    user_agent     TEXT,
    status         TEXT NOT NULL DEFAULT 'success',
    org_id         INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO audit_logs_rebuild ("id", "user_id", "username", "action", "resource_type", "resource_id", "resource_name", "detail", "ip_address", "user_agent", "status", "org_id", "created_at")
SELECT "id", "user_id", "username", "action", "resource_type", "resource_id", "resource_name", "detail", "ip_address", "user_agent", "status", "org_id", datetime("created_at")
FROM audit_logs;
DROP TABLE audit_logs;
ALTER TABLE audit_logs_rebuild RENAME TO audit_logs;
CREATE INDEX IF NOT EXISTS idx_audit_logs_action ON audit_logs(action);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action_created ON audit_logs(action, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_audit_logs_org_id ON audit_logs(org_id);
CREATE INDEX IF NOT EXISTS idx_audit_logs_resource ON audit_logs(resource_type, resource_id);
CREATE INDEX IF NOT EXISTS idx_audit_logs_resource_type_created ON audit_logs(resource_type, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_user_id ON audit_logs(user_id);

-- ==== budget_alerts ====
CREATE TABLE budget_alerts_rebuild (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    team_id          INTEGER REFERENCES teams(id) ON DELETE CASCADE,
    key_id           INTEGER REFERENCES api_keys(id) ON DELETE CASCADE,
    org_id           INTEGER,
    threshold_pct    INTEGER NOT NULL,
    webhook_url      TEXT NOT NULL,
    last_triggered_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO budget_alerts_rebuild ("id", "team_id", "key_id", "org_id", "threshold_pct", "webhook_url", "last_triggered_at", "created_at", "deleted_at")
SELECT "id", "team_id", "key_id", "org_id", "threshold_pct", "webhook_url", datetime("last_triggered_at"), datetime("created_at"), datetime("deleted_at")
FROM budget_alerts;
DROP TABLE budget_alerts;
ALTER TABLE budget_alerts_rebuild RENAME TO budget_alerts;
CREATE INDEX IF NOT EXISTS idx_budget_alerts_deleted_at ON budget_alerts(deleted_at);
CREATE INDEX IF NOT EXISTS idx_budget_alerts_key ON budget_alerts(key_id);
CREATE INDEX IF NOT EXISTS idx_budget_alerts_team ON budget_alerts(team_id);

-- ==== budget_recommendations ====
CREATE TABLE budget_recommendations_rebuild (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    target_type       TEXT NOT NULL,
    target_id         INTEGER NOT NULL,
    period            TEXT NOT NULL DEFAULT 'monthly',
    recommended_budget REAL NOT NULL,
    current_budget    REAL NOT NULL DEFAULT 0,
    avg_period_spend  REAL NOT NULL DEFAULT 0,
    growth_rate       REAL NOT NULL DEFAULT 0,
    confidence        REAL NOT NULL DEFAULT 0,
    reasoning         TEXT NOT NULL DEFAULT '',
    org_id            INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO budget_recommendations_rebuild ("id", "target_type", "target_id", "period", "recommended_budget", "current_budget", "avg_period_spend", "growth_rate", "confidence", "reasoning", "org_id", "created_at")
SELECT "id", "target_type", "target_id", "period", "recommended_budget", "current_budget", "avg_period_spend", "growth_rate", "confidence", "reasoning", "org_id", datetime("created_at")
FROM budget_recommendations;
DROP TABLE budget_recommendations;
ALTER TABLE budget_recommendations_rebuild RENAME TO budget_recommendations;
CREATE INDEX IF NOT EXISTS idx_budget_recommendations_org_id ON budget_recommendations(org_id);
CREATE INDEX IF NOT EXISTS idx_budget_recs_created ON budget_recommendations(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_budget_recs_target ON budget_recommendations(target_type, target_id);

-- ==== budget_requests ====
CREATE TABLE budget_requests_rebuild (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    target_type        TEXT NOT NULL,
    target_id          INTEGER NOT NULL,
    period             TEXT NOT NULL DEFAULT 'monthly',
    current_budget     REAL NOT NULL DEFAULT 0,
    requested_budget   REAL NOT NULL,
    reason             TEXT NOT NULL DEFAULT '',
    recommendation_id  INTEGER,
    status             TEXT NOT NULL DEFAULT 'pending',
    created_by         INTEGER NOT NULL,
    reviewed_by        INTEGER,
    review_comment     TEXT NOT NULL DEFAULT '',
    reviewed_at DATETIME,
    org_id             INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO budget_requests_rebuild ("id", "target_type", "target_id", "period", "current_budget", "requested_budget", "reason", "recommendation_id", "status", "created_by", "reviewed_by", "review_comment", "reviewed_at", "org_id", "created_at", "updated_at")
SELECT "id", "target_type", "target_id", "period", "current_budget", "requested_budget", "reason", "recommendation_id", "status", "created_by", "reviewed_by", "review_comment", datetime("reviewed_at"), "org_id", datetime("created_at"), datetime("updated_at")
FROM budget_requests;
DROP TABLE budget_requests;
ALTER TABLE budget_requests_rebuild RENAME TO budget_requests;
CREATE INDEX IF NOT EXISTS idx_budget_reqs_created ON budget_requests(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_creator ON budget_requests(created_by);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_reviewer ON budget_requests(reviewed_by);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_status ON budget_requests(status);
CREATE INDEX IF NOT EXISTS idx_budget_reqs_target ON budget_requests(target_type, target_id);
CREATE INDEX IF NOT EXISTS idx_budget_requests_org_id ON budget_requests(org_id);

-- ==== budget_snapshots ====
CREATE TABLE budget_snapshots_rebuild (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    target_type TEXT NOT NULL,
    target_id   INTEGER NOT NULL,
    period_key  TEXT NOT NULL,
    spent       REAL NOT NULL DEFAULT 0,
    budget      REAL NOT NULL DEFAULT 0,
    org_id      INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    UNIQUE (target_type, target_id, period_key)
);
INSERT INTO budget_snapshots_rebuild ("id", "target_type", "target_id", "period_key", "spent", "budget", "org_id", "created_at")
SELECT "id", "target_type", "target_id", "period_key", "spent", "budget", "org_id", datetime("created_at")
FROM budget_snapshots;
DROP TABLE budget_snapshots;
ALTER TABLE budget_snapshots_rebuild RENAME TO budget_snapshots;
CREATE INDEX IF NOT EXISTS idx_budget_snapshots_org_id ON budget_snapshots(org_id);

-- ==== datalens_agg_status ====
CREATE TABLE datalens_agg_status_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    agg_level       TEXT NOT NULL,
    agg_type        TEXT NOT NULL,
    last_success_at DATETIME NOT NULL,
    last_duration_ms INTEGER NOT NULL DEFAULT 0,
    rows_affected   INTEGER NOT NULL DEFAULT 0,
    error_message   TEXT,
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO datalens_agg_status_rebuild ("id", "agg_level", "agg_type", "last_success_at", "last_duration_ms", "rows_affected", "error_message", "updated_at")
SELECT "id", "agg_level", "agg_type", datetime("last_success_at"), "last_duration_ms", "rows_affected", "error_message", datetime("updated_at")
FROM datalens_agg_status;
DROP TABLE datalens_agg_status;
ALTER TABLE datalens_agg_status_rebuild RENAME TO datalens_agg_status;
CREATE UNIQUE INDEX IF NOT EXISTS idx_das_level_type ON datalens_agg_status (agg_level, agg_type);

-- ==== datalens_daily_metrics ====
CREATE TABLE datalens_daily_metrics_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id          INTEGER NOT NULL,
    agg_level       TEXT NOT NULL,
    team_id         INTEGER,
    api_key_id      INTEGER,
    provider_id     INTEGER,
    model_name      TEXT,
    route_type      TEXT,
    status_group    INTEGER NOT NULL DEFAULT 200,
    day_bucket DATETIME NOT NULL,
    request_count       INTEGER NOT NULL DEFAULT 0,
    input_tokens        INTEGER NOT NULL DEFAULT 0,
    output_tokens       INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
    total_cost          REAL    NOT NULL DEFAULT 0,
    total_latency_ms    INTEGER NOT NULL DEFAULT 0,
    min_latency_ms      INTEGER NOT NULL DEFAULT 0,
    max_latency_ms      INTEGER NOT NULL DEFAULT 0,
    latency_samples     INTEGER NOT NULL DEFAULT 0,
    first_token_samples INTEGER NOT NULL DEFAULT 0,
    total_first_token_ms INTEGER NOT NULL DEFAULT 0,
    error_count         INTEGER NOT NULL DEFAULT 0,
    fallback_count      INTEGER NOT NULL DEFAULT 0,
    retry_count         INTEGER NOT NULL DEFAULT 0,
    guardrail_blocks    INTEGER NOT NULL DEFAULT 0,
    cache_hits          INTEGER NOT NULL DEFAULT 0,
    distinct_sessions   INTEGER NOT NULL DEFAULT 0,
    distinct_keys       INTEGER NOT NULL DEFAULT 0,
    latency_bucket_50   INTEGER NOT NULL DEFAULT 0,
    latency_bucket_100  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_200  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_500  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_1000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_2000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_5000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_slow INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
, ctx_system_tokens INTEGER NOT NULL DEFAULT 0, ctx_history_tokens INTEGER NOT NULL DEFAULT 0, ctx_question_tokens INTEGER NOT NULL DEFAULT 0, ctx_tool_tokens INTEGER NOT NULL DEFAULT 0, ctx_tool_output_tokens INTEGER NOT NULL DEFAULT 0, ctx_total_window INTEGER NOT NULL DEFAULT 0, ctx_analyzed_count INTEGER NOT NULL DEFAULT 0, ctx_overflow_count INTEGER NOT NULL DEFAULT 0, ctx_window_unknown_count INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_lt50 INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_50_80 INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_80_95 INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_gt95 INTEGER NOT NULL DEFAULT 0);
INSERT INTO datalens_daily_metrics_rebuild ("id", "org_id", "agg_level", "team_id", "api_key_id", "provider_id", "model_name", "route_type", "status_group", "day_bucket", "request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens", "total_cost", "total_latency_ms", "min_latency_ms", "max_latency_ms", "latency_samples", "first_token_samples", "total_first_token_ms", "error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits", "distinct_sessions", "distinct_keys", "latency_bucket_50", "latency_bucket_100", "latency_bucket_200", "latency_bucket_500", "latency_bucket_1000", "latency_bucket_2000", "latency_bucket_5000", "latency_bucket_slow", "created_at", "ctx_system_tokens", "ctx_history_tokens", "ctx_question_tokens", "ctx_tool_tokens", "ctx_tool_output_tokens", "ctx_total_window", "ctx_analyzed_count", "ctx_overflow_count", "ctx_window_unknown_count", "ctx_util_bucket_lt50", "ctx_util_bucket_50_80", "ctx_util_bucket_80_95", "ctx_util_bucket_gt95")
SELECT "id", "org_id", "agg_level", "team_id", "api_key_id", "provider_id", "model_name", "route_type", "status_group", datetime("day_bucket"), "request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens", "total_cost", "total_latency_ms", "min_latency_ms", "max_latency_ms", "latency_samples", "first_token_samples", "total_first_token_ms", "error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits", "distinct_sessions", "distinct_keys", "latency_bucket_50", "latency_bucket_100", "latency_bucket_200", "latency_bucket_500", "latency_bucket_1000", "latency_bucket_2000", "latency_bucket_5000", "latency_bucket_slow", datetime("created_at"), "ctx_system_tokens", "ctx_history_tokens", "ctx_question_tokens", "ctx_tool_tokens", "ctx_tool_output_tokens", "ctx_total_window", "ctx_analyzed_count", "ctx_overflow_count", "ctx_window_unknown_count", "ctx_util_bucket_lt50", "ctx_util_bucket_50_80", "ctx_util_bucket_80_95", "ctx_util_bucket_gt95"
FROM datalens_daily_metrics;
DROP TABLE datalens_daily_metrics;
ALTER TABLE datalens_daily_metrics_rebuild RENAME TO datalens_daily_metrics;
CREATE INDEX IF NOT EXISTS idx_ddm_org_day ON datalens_daily_metrics (org_id, day_bucket);

-- ==== datalens_hourly_metrics ====
CREATE TABLE datalens_hourly_metrics_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id          INTEGER NOT NULL,
    agg_level       TEXT NOT NULL,
    team_id         INTEGER,
    api_key_id      INTEGER,
    provider_id     INTEGER,
    model_name      TEXT,
    route_type      TEXT,
    status_group    INTEGER NOT NULL DEFAULT 200,
    hour_bucket DATETIME NOT NULL,
    request_count       INTEGER NOT NULL DEFAULT 0,
    input_tokens        INTEGER NOT NULL DEFAULT 0,
    output_tokens       INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
    total_cost          REAL    NOT NULL DEFAULT 0,
    total_latency_ms    INTEGER NOT NULL DEFAULT 0,
    min_latency_ms      INTEGER NOT NULL DEFAULT 0,
    max_latency_ms      INTEGER NOT NULL DEFAULT 0,
    latency_samples     INTEGER NOT NULL DEFAULT 0,
    first_token_samples INTEGER NOT NULL DEFAULT 0,
    total_first_token_ms INTEGER NOT NULL DEFAULT 0,
    error_count         INTEGER NOT NULL DEFAULT 0,
    fallback_count      INTEGER NOT NULL DEFAULT 0,
    retry_count         INTEGER NOT NULL DEFAULT 0,
    guardrail_blocks    INTEGER NOT NULL DEFAULT 0,
    cache_hits          INTEGER NOT NULL DEFAULT 0,
    distinct_sessions   INTEGER NOT NULL DEFAULT 0,
    distinct_keys       INTEGER NOT NULL DEFAULT 0,
    latency_bucket_50   INTEGER NOT NULL DEFAULT 0,
    latency_bucket_100  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_200  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_500  INTEGER NOT NULL DEFAULT 0,
    latency_bucket_1000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_2000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_5000 INTEGER NOT NULL DEFAULT 0,
    latency_bucket_slow INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
, ctx_system_tokens INTEGER NOT NULL DEFAULT 0, ctx_history_tokens INTEGER NOT NULL DEFAULT 0, ctx_question_tokens INTEGER NOT NULL DEFAULT 0, ctx_tool_tokens INTEGER NOT NULL DEFAULT 0, ctx_tool_output_tokens INTEGER NOT NULL DEFAULT 0, ctx_total_window INTEGER NOT NULL DEFAULT 0, ctx_analyzed_count INTEGER NOT NULL DEFAULT 0, ctx_overflow_count INTEGER NOT NULL DEFAULT 0, ctx_window_unknown_count INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_lt50 INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_50_80 INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_80_95 INTEGER NOT NULL DEFAULT 0, ctx_util_bucket_gt95 INTEGER NOT NULL DEFAULT 0);
INSERT INTO datalens_hourly_metrics_rebuild ("id", "org_id", "agg_level", "team_id", "api_key_id", "provider_id", "model_name", "route_type", "status_group", "hour_bucket", "request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens", "total_cost", "total_latency_ms", "min_latency_ms", "max_latency_ms", "latency_samples", "first_token_samples", "total_first_token_ms", "error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits", "distinct_sessions", "distinct_keys", "latency_bucket_50", "latency_bucket_100", "latency_bucket_200", "latency_bucket_500", "latency_bucket_1000", "latency_bucket_2000", "latency_bucket_5000", "latency_bucket_slow", "created_at", "ctx_system_tokens", "ctx_history_tokens", "ctx_question_tokens", "ctx_tool_tokens", "ctx_tool_output_tokens", "ctx_total_window", "ctx_analyzed_count", "ctx_overflow_count", "ctx_window_unknown_count", "ctx_util_bucket_lt50", "ctx_util_bucket_50_80", "ctx_util_bucket_80_95", "ctx_util_bucket_gt95")
SELECT "id", "org_id", "agg_level", "team_id", "api_key_id", "provider_id", "model_name", "route_type", "status_group", datetime("hour_bucket"), "request_count", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens", "total_cost", "total_latency_ms", "min_latency_ms", "max_latency_ms", "latency_samples", "first_token_samples", "total_first_token_ms", "error_count", "fallback_count", "retry_count", "guardrail_blocks", "cache_hits", "distinct_sessions", "distinct_keys", "latency_bucket_50", "latency_bucket_100", "latency_bucket_200", "latency_bucket_500", "latency_bucket_1000", "latency_bucket_2000", "latency_bucket_5000", "latency_bucket_slow", datetime("created_at"), "ctx_system_tokens", "ctx_history_tokens", "ctx_question_tokens", "ctx_tool_tokens", "ctx_tool_output_tokens", "ctx_total_window", "ctx_analyzed_count", "ctx_overflow_count", "ctx_window_unknown_count", "ctx_util_bucket_lt50", "ctx_util_bucket_50_80", "ctx_util_bucket_80_95", "ctx_util_bucket_gt95"
FROM datalens_hourly_metrics;
DROP TABLE datalens_hourly_metrics;
ALTER TABLE datalens_hourly_metrics_rebuild RENAME TO datalens_hourly_metrics;
CREATE INDEX IF NOT EXISTS idx_dhm_key_hour      ON datalens_hourly_metrics (org_id, api_key_id, hour_bucket)
    WHERE api_key_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dhm_level_hour    ON datalens_hourly_metrics (org_id, agg_level, hour_bucket);
CREATE INDEX IF NOT EXISTS idx_dhm_model_hour    ON datalens_hourly_metrics (org_id, model_name, hour_bucket)
    WHERE model_name IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dhm_org_hour      ON datalens_hourly_metrics (org_id, hour_bucket);
CREATE INDEX IF NOT EXISTS idx_dhm_provider_hour ON datalens_hourly_metrics (org_id, provider_id, hour_bucket)
    WHERE provider_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dhm_team_hour     ON datalens_hourly_metrics (org_id, team_id, hour_bucket)
    WHERE team_id IS NOT NULL;

-- ==== datalens_partition_marker ====
CREATE TABLE datalens_partition_marker_rebuild (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    partitioned  INTEGER NOT NULL DEFAULT 0,
    migrated_at DATETIME,
    note         TEXT
);
INSERT INTO datalens_partition_marker_rebuild ("id", "partitioned", "migrated_at", "note")
SELECT "id", "partitioned", datetime("migrated_at"), "note"
FROM datalens_partition_marker;
DROP TABLE datalens_partition_marker;
ALTER TABLE datalens_partition_marker_rebuild RENAME TO datalens_partition_marker;

-- ==== datalens_reports ====
CREATE TABLE datalens_reports_rebuild (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id      INTEGER NOT NULL,
    user_id     INTEGER NOT NULL,
    name        TEXT NOT NULL,
    description TEXT,
    type        TEXT NOT NULL DEFAULT 'custom',
    template_id TEXT,
    scope       TEXT NOT NULL DEFAULT 'private',
    config      TEXT NOT NULL,
    is_pinned   INTEGER NOT NULL DEFAULT 0,
    version     INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO datalens_reports_rebuild ("id", "org_id", "user_id", "name", "description", "type", "template_id", "scope", "config", "is_pinned", "version", "created_at", "updated_at", "deleted_at")
SELECT "id", "org_id", "user_id", "name", "description", "type", "template_id", "scope", "config", "is_pinned", "version", datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM datalens_reports;
DROP TABLE datalens_reports;
ALTER TABLE datalens_reports_rebuild RENAME TO datalens_reports;
CREATE INDEX IF NOT EXISTS idx_dr_deleted  ON datalens_reports (deleted_at) WHERE deleted_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dr_org_user ON datalens_reports (org_id, user_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_dr_template ON datalens_reports (org_id, template_id) WHERE deleted_at IS NULL;

-- ==== datalens_schedules ====
CREATE TABLE datalens_schedules_rebuild (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id      INTEGER NOT NULL,
    user_id     INTEGER NOT NULL,
    team_id     INTEGER,
    name        TEXT NOT NULL,
    report_id   INTEGER NOT NULL,
    cron        TEXT NOT NULL,
    timezone    TEXT NOT NULL DEFAULT 'Asia/Shanghai',
    channels    TEXT NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1,
    last_run_at DATETIME,
    next_run_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO datalens_schedules_rebuild ("id", "org_id", "user_id", "team_id", "name", "report_id", "cron", "timezone", "channels", "enabled", "last_run_at", "next_run_at", "created_at", "updated_at", "deleted_at")
SELECT "id", "org_id", "user_id", "team_id", "name", "report_id", "cron", "timezone", "channels", "enabled", datetime("last_run_at"), datetime("next_run_at"), datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM datalens_schedules;
DROP TABLE datalens_schedules;
ALTER TABLE datalens_schedules_rebuild RENAME TO datalens_schedules;
CREATE INDEX IF NOT EXISTS idx_ds_org ON datalens_schedules (org_id, enabled, next_run_at) WHERE deleted_at IS NULL;

-- ==== error_classification_rules ====
CREATE TABLE error_classification_rules_rebuild (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    match_field    VARCHAR(16) NOT NULL,
    pattern        VARCHAR(128) NOT NULL,
    classification VARCHAR(16) NOT NULL DEFAULT 'quota',
    provider_type  VARCHAR(32),
    scope          VARCHAR(16) NOT NULL DEFAULT 'account',
    priority       INTEGER NOT NULL DEFAULT 100,
    enabled        INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO error_classification_rules_rebuild ("id", "match_field", "pattern", "classification", "provider_type", "scope", "priority", "enabled", "created_at", "updated_at")
SELECT "id", "match_field", "pattern", "classification", "provider_type", "scope", "priority", "enabled", datetime("created_at"), datetime("updated_at")
FROM error_classification_rules;
DROP TABLE error_classification_rules;
ALTER TABLE error_classification_rules_rebuild RENAME TO error_classification_rules;
CREATE INDEX IF NOT EXISTS idx_error_rules_enabled ON error_classification_rules(enabled);

-- ==== guardrail_alert_logs ====
CREATE TABLE guardrail_alert_logs_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id         INTEGER NOT NULL,
    alert_rule_id   INTEGER,
    rule_name       TEXT,
    engine_type     TEXT,
    severity        TEXT,
    action          TEXT,
    direction       TEXT,
    reason          TEXT,
    model           TEXT,
    content_preview TEXT,
    api_key_id      INTEGER,
    team_id         INTEGER,
    channels        TEXT,
    status          TEXT,
    agent_type      TEXT,
    org_id          INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
, rule_version INTEGER NOT NULL DEFAULT 0, matched TEXT);
INSERT INTO guardrail_alert_logs_rebuild ("id", "rule_id", "alert_rule_id", "rule_name", "engine_type", "severity", "action", "direction", "reason", "model", "content_preview", "api_key_id", "team_id", "channels", "status", "agent_type", "org_id", "created_at", "rule_version", "matched")
SELECT "id", "rule_id", "alert_rule_id", "rule_name", "engine_type", "severity", "action", "direction", "reason", "model", "content_preview", "api_key_id", "team_id", "channels", "status", "agent_type", "org_id", datetime("created_at"), "rule_version", "matched"
FROM guardrail_alert_logs;
DROP TABLE guardrail_alert_logs;
ALTER TABLE guardrail_alert_logs_rebuild RENAME TO guardrail_alert_logs;
CREATE INDEX IF NOT EXISTS idx_alert_logs_action ON guardrail_alert_logs(action);
CREATE INDEX IF NOT EXISTS idx_alert_logs_created_at ON guardrail_alert_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_alert_logs_rule_id ON guardrail_alert_logs(rule_id);
CREATE INDEX IF NOT EXISTS idx_alert_logs_severity ON guardrail_alert_logs(severity);
CREATE INDEX IF NOT EXISTS idx_alert_logs_team_id ON guardrail_alert_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_guardrail_alert_logs_org_created ON guardrail_alert_logs (org_id, created_at);

-- ==== guardrail_alert_rules ====
CREATE TABLE guardrail_alert_rules_rebuild (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id           INTEGER NOT NULL REFERENCES guardrail_rules(id) ON DELETE CASCADE,
    team_id           INTEGER,
    channels          TEXT NOT NULL DEFAULT '[]',
    cooldown_minutes  INTEGER NOT NULL DEFAULT 5,
    enabled           INTEGER NOT NULL DEFAULT 1,
    last_triggered_at DATETIME,
    org_id            INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    UNIQUE (rule_id)
);
INSERT INTO guardrail_alert_rules_rebuild ("id", "rule_id", "team_id", "channels", "cooldown_minutes", "enabled", "last_triggered_at", "org_id", "created_at", "updated_at")
SELECT "id", "rule_id", "team_id", "channels", "cooldown_minutes", "enabled", datetime("last_triggered_at"), "org_id", datetime("created_at"), datetime("updated_at")
FROM guardrail_alert_rules;
DROP TABLE guardrail_alert_rules;
ALTER TABLE guardrail_alert_rules_rebuild RENAME TO guardrail_alert_rules;
CREATE INDEX IF NOT EXISTS idx_alert_rules_team_id ON guardrail_alert_rules(team_id);

-- ==== insights ====
CREATE TABLE insights_rebuild (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    period       TEXT NOT NULL DEFAULT 'monthly',
    period_key   TEXT NOT NULL,
    scope        TEXT NOT NULL DEFAULT 'global',
    scope_id     INTEGER NOT NULL DEFAULT 0,
    insight_type TEXT NOT NULL DEFAULT 'summary',
    title        TEXT NOT NULL DEFAULT '',
    content      TEXT NOT NULL,
    model_used   TEXT NOT NULL DEFAULT '',
    tokens_used  INTEGER NOT NULL DEFAULT 0,
    org_id       INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO insights_rebuild ("id", "period", "period_key", "scope", "scope_id", "insight_type", "title", "content", "model_used", "tokens_used", "org_id", "created_at")
SELECT "id", "period", "period_key", "scope", "scope_id", "insight_type", "title", "content", "model_used", "tokens_used", "org_id", datetime("created_at")
FROM insights;
DROP TABLE insights;
ALTER TABLE insights_rebuild RENAME TO insights;
CREATE INDEX IF NOT EXISTS idx_insights_org_id ON insights(org_id);
CREATE INDEX IF NOT EXISTS idx_insights_period ON insights(period_key DESC);
CREATE INDEX IF NOT EXISTS idx_insights_scope ON insights(scope, scope_id);
CREATE INDEX IF NOT EXISTS idx_insights_type ON insights(insight_type);
CREATE UNIQUE INDEX IF NOT EXISTS idx_insights_unique ON insights(period_key, scope, scope_id, insight_type);

-- ==== mcp_server_permissions ====
CREATE TABLE mcp_server_permissions_rebuild (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id      INTEGER NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    principal_type TEXT NOT NULL,
    principal_id   INTEGER NOT NULL,
    allow_tools    TEXT DEFAULT '["*"]',
    deny_tools     TEXT DEFAULT '[]',
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    UNIQUE (server_id, principal_type, principal_id)
);
INSERT INTO mcp_server_permissions_rebuild ("id", "server_id", "principal_type", "principal_id", "allow_tools", "deny_tools", "created_at")
SELECT "id", "server_id", "principal_type", "principal_id", "allow_tools", "deny_tools", datetime("created_at")
FROM mcp_server_permissions;
DROP TABLE mcp_server_permissions;
ALTER TABLE mcp_server_permissions_rebuild RENAME TO mcp_server_permissions;
CREATE INDEX IF NOT EXISTS idx_mcp_perm_principal ON mcp_server_permissions(principal_type, principal_id);

-- ==== mcp_servers ====
CREATE TABLE mcp_servers_rebuild (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    name              TEXT NOT NULL UNIQUE,
    display_name      TEXT,
    description       TEXT,
    transport_type    TEXT NOT NULL,
    url               TEXT,
    stdio_config      TEXT,
    auth_type         TEXT DEFAULT 'none',
    auth_config       TEXT,
    custom_headers    TEXT DEFAULT '{}',
    status            INTEGER NOT NULL DEFAULT 1,
    health_status     INTEGER NOT NULL DEFAULT 0,
    last_health_check TEXT,
    tool_count        INTEGER DEFAULT 0,
    enabled           INTEGER DEFAULT 1,
    tier_required     TEXT DEFAULT 'community',
    created_by        INTEGER,
    org_id            INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO mcp_servers_rebuild ("id", "name", "display_name", "description", "transport_type", "url", "stdio_config", "auth_type", "auth_config", "custom_headers", "status", "health_status", "last_health_check", "tool_count", "enabled", "tier_required", "created_by", "org_id", "created_at", "updated_at", "deleted_at")
SELECT "id", "name", "display_name", "description", "transport_type", "url", "stdio_config", "auth_type", "auth_config", "custom_headers", "status", "health_status", "last_health_check", "tool_count", "enabled", "tier_required", "created_by", "org_id", datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM mcp_servers;
DROP TABLE mcp_servers;
ALTER TABLE mcp_servers_rebuild RENAME TO mcp_servers;
CREATE INDEX IF NOT EXISTS idx_mcp_servers_deleted ON mcp_servers(deleted_at);
CREATE INDEX IF NOT EXISTS idx_mcp_servers_enabled ON mcp_servers(enabled);
CREATE INDEX IF NOT EXISTS idx_mcp_servers_org_id ON mcp_servers(org_id);
CREATE INDEX IF NOT EXISTS idx_mcp_servers_status ON mcp_servers(status);

-- ==== mcp_tool_call_logs ====
CREATE TABLE mcp_tool_call_logs_rebuild (
    id           INTEGER,
    request_id   TEXT,
    server_id    INTEGER,
    server_name  TEXT,
    tool_name    TEXT,
    method       TEXT,
    input_size   INTEGER DEFAULT 0,
    output_size  INTEGER DEFAULT 0,
    duration     INTEGER DEFAULT 0,
    status       INTEGER NOT NULL,
    error_code   INTEGER,
    error_msg    TEXT,
    api_key_id   INTEGER,
    user_id      INTEGER,
    team_id      INTEGER,
    blocked_by   TEXT,
    org_id       INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (id, created_at)
);
INSERT INTO mcp_tool_call_logs_rebuild ("id", "request_id", "server_id", "server_name", "tool_name", "method", "input_size", "output_size", "duration", "status", "error_code", "error_msg", "api_key_id", "user_id", "team_id", "blocked_by", "org_id", "created_at")
SELECT "id", "request_id", "server_id", "server_name", "tool_name", "method", "input_size", "output_size", "duration", "status", "error_code", "error_msg", "api_key_id", "user_id", "team_id", "blocked_by", "org_id", datetime("created_at")
FROM mcp_tool_call_logs;
DROP TABLE mcp_tool_call_logs;
ALTER TABLE mcp_tool_call_logs_rebuild RENAME TO mcp_tool_call_logs;
CREATE INDEX IF NOT EXISTS idx_mcp_logs_key ON mcp_tool_call_logs(api_key_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_org_id ON mcp_tool_call_logs(org_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_server ON mcp_tool_call_logs(server_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_team ON mcp_tool_call_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_mcp_logs_time ON mcp_tool_call_logs(created_at);

-- ==== mcp_tool_call_logs_archive ====
CREATE TABLE mcp_tool_call_logs_archive_rebuild (
    id           INTEGER PRIMARY KEY,
    request_id   TEXT,
    server_id    INTEGER,
    server_name  TEXT,
    tool_name    TEXT,
    method       TEXT,
    input_size   INTEGER DEFAULT 0,
    output_size  INTEGER DEFAULT 0,
    duration     INTEGER DEFAULT 0,
    status       INTEGER NOT NULL,
    error_code   INTEGER,
    error_msg    TEXT,
    api_key_id   INTEGER,
    user_id      INTEGER,
    team_id      INTEGER,
    blocked_by   TEXT,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO mcp_tool_call_logs_archive_rebuild ("id", "request_id", "server_id", "server_name", "tool_name", "method", "input_size", "output_size", "duration", "status", "error_code", "error_msg", "api_key_id", "user_id", "team_id", "blocked_by", "created_at")
SELECT "id", "request_id", "server_id", "server_name", "tool_name", "method", "input_size", "output_size", "duration", "status", "error_code", "error_msg", "api_key_id", "user_id", "team_id", "blocked_by", datetime("created_at")
FROM mcp_tool_call_logs_archive;
DROP TABLE mcp_tool_call_logs_archive;
ALTER TABLE mcp_tool_call_logs_archive_rebuild RENAME TO mcp_tool_call_logs_archive;

-- ==== optimization_actions ====
CREATE TABLE optimization_actions_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    action_type     TEXT NOT NULL,
    title           TEXT NOT NULL,
    description     TEXT NOT NULL,
    priority        TEXT NOT NULL DEFAULT 'medium',
    status          TEXT NOT NULL DEFAULT 'pending',
    payload         TEXT NOT NULL DEFAULT '{}',
    saving_estimate REAL DEFAULT 0,
    org_id          INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    applied_at DATETIME,
    applied_by      INTEGER,
    dismissed_at DATETIME,
    dismissed_by    INTEGER
);
INSERT INTO optimization_actions_rebuild ("id", "action_type", "title", "description", "priority", "status", "payload", "saving_estimate", "org_id", "created_at", "applied_at", "applied_by", "dismissed_at", "dismissed_by")
SELECT "id", "action_type", "title", "description", "priority", "status", "payload", "saving_estimate", "org_id", datetime("created_at"), datetime("applied_at"), "applied_by", datetime("dismissed_at"), "dismissed_by"
FROM optimization_actions;
DROP TABLE optimization_actions;
ALTER TABLE optimization_actions_rebuild RENAME TO optimization_actions;
CREATE INDEX IF NOT EXISTS idx_opt_actions_created ON optimization_actions(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_opt_actions_priority ON optimization_actions(priority);
CREATE INDEX IF NOT EXISTS idx_opt_actions_status ON optimization_actions(status);
CREATE INDEX IF NOT EXISTS idx_opt_actions_type ON optimization_actions(action_type);
CREATE INDEX IF NOT EXISTS idx_optimization_actions_org_id ON optimization_actions(org_id);

-- ==== organization_members ====
CREATE TABLE organization_members_rebuild (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id     INTEGER NOT NULL REFERENCES organizations(id),
    user_id    INTEGER NOT NULL REFERENCES users(id),
    role       TEXT NOT NULL,
    joined_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME,
    UNIQUE (org_id, user_id)
);
INSERT INTO organization_members_rebuild ("id", "org_id", "user_id", "role", "joined_at", "deleted_at")
SELECT "id", "org_id", "user_id", "role", datetime("joined_at"), datetime("deleted_at")
FROM organization_members;
DROP TABLE organization_members;
ALTER TABLE organization_members_rebuild RENAME TO organization_members;
CREATE INDEX IF NOT EXISTS idx_org_members_org_id ON organization_members(org_id);
CREATE INDEX IF NOT EXISTS idx_org_members_user_id ON organization_members(user_id);

-- ==== organizations ====
CREATE TABLE organizations_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL,
    display_name    TEXT NOT NULL,
    description     TEXT,
    status          INTEGER NOT NULL DEFAULT 1,
    budget_limit    REAL NOT NULL DEFAULT 0,
    budget_period   TEXT NOT NULL DEFAULT 'monthly',
    rpm_limit       INTEGER NOT NULL DEFAULT 0,
    tpm_limit       INTEGER NOT NULL DEFAULT 0,
    settings        TEXT,
    created_by_id   INTEGER REFERENCES users(id),
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO organizations_rebuild ("id", "name", "display_name", "description", "status", "budget_limit", "budget_period", "rpm_limit", "tpm_limit", "settings", "created_by_id", "created_at", "updated_at", "deleted_at")
SELECT "id", "name", "display_name", "description", "status", "budget_limit", "budget_period", "rpm_limit", "tpm_limit", "settings", "created_by_id", datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM organizations;
DROP TABLE organizations;
ALTER TABLE organizations_rebuild RENAME TO organizations;
CREATE UNIQUE INDEX IF NOT EXISTS organizations_name_active_idx
    ON organizations(name) WHERE deleted_at IS NULL;

-- ==== provider_models ====
CREATE TABLE provider_models_rebuild (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_id      INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    model_name       TEXT NOT NULL,
    provider_model   TEXT NOT NULL,
    weight           INTEGER NOT NULL DEFAULT 0,
    priority         INTEGER NOT NULL DEFAULT 1,
    status           INTEGER NOT NULL DEFAULT 1,
    max_context      INTEGER,
    input_price      REAL NOT NULL DEFAULT 0,
    output_price     REAL NOT NULL DEFAULT 0,
    routing_strategy TEXT NOT NULL DEFAULT 'weighted_random',
    extra_config     TEXT,
    org_id           INTEGER REFERENCES organizations(id),
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO provider_models_rebuild ("id", "provider_id", "model_name", "provider_model", "weight", "priority", "status", "max_context", "input_price", "output_price", "routing_strategy", "extra_config", "org_id", "created_at", "updated_at", "deleted_at")
SELECT "id", "provider_id", "model_name", "provider_model", "weight", "priority", "status", "max_context", "input_price", "output_price", "routing_strategy", "extra_config", "org_id", datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM provider_models;
DROP TABLE provider_models;
ALTER TABLE provider_models_rebuild RENAME TO provider_models;
CREATE INDEX IF NOT EXISTS idx_provider_models_deleted_at ON provider_models(deleted_at);
CREATE INDEX IF NOT EXISTS idx_provider_models_model_status ON provider_models(model_name, status);
CREATE UNIQUE INDEX IF NOT EXISTS provider_models_active_unique
    ON provider_models(provider_id, model_name, provider_model) WHERE deleted_at IS NULL;

-- ==== providers ====
CREATE TABLE providers_rebuild (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT UNIQUE NOT NULL,
    display_name  TEXT NOT NULL,
    adapter_type  TEXT NOT NULL,
    base_url      TEXT NOT NULL,
    api_key       TEXT NOT NULL,
    extra_config  TEXT,
    status        INTEGER NOT NULL DEFAULT 1,
    org_id        INTEGER REFERENCES organizations(id),
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO providers_rebuild ("id", "name", "display_name", "adapter_type", "base_url", "api_key", "extra_config", "status", "org_id", "created_at", "updated_at", "deleted_at")
SELECT "id", "name", "display_name", "adapter_type", "base_url", "api_key", "extra_config", "status", "org_id", datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM providers;
DROP TABLE providers;
ALTER TABLE providers_rebuild RENAME TO providers;
CREATE INDEX IF NOT EXISTS idx_providers_deleted_at ON providers(deleted_at);
CREATE INDEX IF NOT EXISTS idx_providers_org_id ON providers(org_id);

-- ==== roles ====
CREATE TABLE roles_rebuild (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT UNIQUE NOT NULL,
    display_name TEXT NOT NULL,
    is_system    INTEGER NOT NULL DEFAULT 0,
    org_id       INTEGER,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO roles_rebuild ("id", "name", "display_name", "is_system", "org_id", "created_at", "deleted_at")
SELECT "id", "name", "display_name", "is_system", "org_id", datetime("created_at"), datetime("deleted_at")
FROM roles;
DROP TABLE roles;
ALTER TABLE roles_rebuild RENAME TO roles;
CREATE INDEX IF NOT EXISTS idx_roles_deleted_at ON roles(deleted_at);

-- ==== system_settings ====
CREATE TABLE system_settings_rebuild (
    key         TEXT PRIMARY KEY,
    value       TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO system_settings_rebuild ("key", "value", "updated_at")
SELECT "key", "value", datetime("updated_at")
FROM system_settings;
DROP TABLE system_settings;
ALTER TABLE system_settings_rebuild RENAME TO system_settings;

-- ==== team_members ====
CREATE TABLE team_members_rebuild (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    team_id    INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL DEFAULT 'member',
    joined_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME,
    UNIQUE (team_id, user_id)
);
INSERT INTO team_members_rebuild ("id", "team_id", "user_id", "role", "joined_at", "deleted_at")
SELECT "id", "team_id", "user_id", "role", datetime("joined_at"), datetime("deleted_at")
FROM team_members;
DROP TABLE team_members;
ALTER TABLE team_members_rebuild RENAME TO team_members;
CREATE INDEX IF NOT EXISTS idx_team_members_deleted_at ON team_members(deleted_at);
CREATE INDEX IF NOT EXISTS idx_team_members_user_id ON team_members(user_id);

-- ==== teams ====
CREATE TABLE teams_rebuild (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT UNIQUE NOT NULL,
    display_name    TEXT NOT NULL,
    description     TEXT,
    budget_limit    REAL NOT NULL DEFAULT 0,
    budget_period   TEXT NOT NULL DEFAULT 'monthly',
    rpm_limit       INTEGER NOT NULL DEFAULT 0,
    tpm_limit       INTEGER NOT NULL DEFAULT 0,
    status          INTEGER NOT NULL DEFAULT 1,
    org_id          INTEGER NOT NULL REFERENCES organizations(id),
    created_by_id   INTEGER NOT NULL REFERENCES users(id),
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
);
INSERT INTO teams_rebuild ("id", "name", "display_name", "description", "budget_limit", "budget_period", "rpm_limit", "tpm_limit", "status", "org_id", "created_by_id", "created_at", "updated_at", "deleted_at")
SELECT "id", "name", "display_name", "description", "budget_limit", "budget_period", "rpm_limit", "tpm_limit", "status", "org_id", "created_by_id", datetime("created_at"), datetime("updated_at"), datetime("deleted_at")
FROM teams;
DROP TABLE teams;
ALTER TABLE teams_rebuild RENAME TO teams;
CREATE INDEX IF NOT EXISTS idx_teams_created_by_id ON teams(created_by_id);
CREATE INDEX IF NOT EXISTS idx_teams_deleted_at ON teams(deleted_at);
CREATE INDEX IF NOT EXISTS idx_teams_org_id ON teams(org_id);

-- ==== users ====
CREATE TABLE users_rebuild (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    username              TEXT UNIQUE NOT NULL,
    password_hash         TEXT NOT NULL,
    display_name          TEXT NOT NULL,
    role_id               INTEGER NOT NULL REFERENCES roles(id),
    status                INTEGER NOT NULL DEFAULT 1,
    email                 TEXT,
    force_password_change INTEGER NOT NULL DEFAULT 0,
    preferences           TEXT,
    org_id                INTEGER,
    last_login_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at DATETIME
, sso_provider_id INTEGER, sso_id TEXT DEFAULT '');
INSERT INTO users_rebuild ("id", "username", "password_hash", "display_name", "role_id", "status", "email", "force_password_change", "preferences", "org_id", "last_login_at", "created_at", "updated_at", "deleted_at", "sso_provider_id", "sso_id")
SELECT "id", "username", "password_hash", "display_name", "role_id", "status", "email", "force_password_change", "preferences", "org_id", datetime("last_login_at"), datetime("created_at"), datetime("updated_at"), datetime("deleted_at"), "sso_provider_id", "sso_id"
FROM users;
DROP TABLE users;
ALTER TABLE users_rebuild RENAME TO users;
CREATE INDEX IF NOT EXISTS idx_users_deleted_at ON users(deleted_at);
CREATE INDEX IF NOT EXISTS idx_users_role_id ON users(role_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_sso
    ON users(sso_provider_id, sso_id)
    WHERE sso_id IS NOT NULL AND sso_id != '' AND deleted_at IS NULL;
PRAGMA foreign_keys = ON;
-- Toolset disappeared events (design §5.1 defer closed): profile rows gain a
-- present flag instead of being deleted on disappearance, so reappearing
-- keeps definition_version continuity and never re-emits first_seen.
ALTER TABLE agent_toolset_profiles ADD COLUMN present INTEGER NOT NULL DEFAULT 1;
-- 同 postgres/000094：org_key = COALESCE(org_id,0) 归一身份列 + 五列唯一索引。
-- sqlite 基线（000001）的 insights 已含 org_id（含 idx_insights_org_id），此处只补
-- org_key 生成列并重建唯一索引——不可 ADD COLUMN org_id（全新/升级库 duplicate
-- column 中断整条迁移链，onboarding sqlite 测试抓到过）。SQLite ALTER ADD COLUMN
-- 仅支持 VIRTUAL 生成列，唯一索引可直接引用。
-- 本文件原为商业 overlay/000018，下沉社区链沿用 18 号原位填洞：sqlite runner 按
-- schema_migrations 已记录版本跳过（商业存量库已记录 18，重放安全）；未记录版本
-- 即使小于当前也会应用（社区存量库补洞生效）。
DROP INDEX IF EXISTS idx_insights_unique;
ALTER TABLE insights ADD COLUMN org_key INTEGER GENERATED ALWAYS AS (COALESCE(org_id, 0));
CREATE UNIQUE INDEX idx_insights_unique ON insights(period_key, scope, scope_id, insight_type, org_key);
-- 审计中心查询索引：username 前缀筛选与 ip 等值筛选（/audit 新筛选参数）。
-- sqlite 链独立编号；沿用本链 CREATE INDEX IF NOT EXISTS 惯例（重复执行幂等）。
CREATE INDEX IF NOT EXISTS idx_audit_logs_username ON audit_logs (username);
CREATE INDEX IF NOT EXISTS idx_audit_logs_ip_address ON audit_logs (ip_address);
ALTER TABLE guardrail_rules ADD COLUMN scope_mode VARCHAR(12) NOT NULL DEFAULT 'all';
ALTER TABLE guardrail_rules ADD COLUMN api_key_ids TEXT;
ALTER TABLE guardrail_rule_versions ADD COLUMN scope_mode VARCHAR(12) NOT NULL DEFAULT 'all';
ALTER TABLE guardrail_rule_versions ADD COLUMN api_key_ids TEXT;
CREATE TABLE security_profiles (
    id INTEGER PRIMARY KEY AUTOINCREMENT, org_id BIGINT NOT NULL, revision BIGINT NOT NULL, published BIGINT NOT NULL DEFAULT 0,
    name VARCHAR(128) NOT NULL, purpose TEXT NOT NULL, allowed_tasks TEXT NOT NULL, forbidden TEXT NOT NULL, data_boundary TEXT NOT NULL
);
CREATE INDEX idx_security_profiles_org ON security_profiles(org_id);
CREATE TABLE security_profile_versions (
    id INTEGER PRIMARY KEY AUTOINCREMENT, profile_id BIGINT NOT NULL, version BIGINT NOT NULL, actor VARCHAR(255) NOT NULL,
    created_at TIMESTAMP NOT NULL, name VARCHAR(128) NOT NULL, purpose TEXT NOT NULL, allowed_tasks TEXT NOT NULL, forbidden TEXT NOT NULL, data_boundary TEXT NOT NULL, UNIQUE(profile_id, version)
);
CREATE TABLE security_profile_bindings (api_key_id BIGINT PRIMARY KEY, profile_id BIGINT NOT NULL);
CREATE TABLE review_services (
    id INTEGER PRIMARY KEY AUTOINCREMENT, org_id BIGINT NOT NULL, name VARCHAR(128) NOT NULL, kind VARCHAR(16) NOT NULL,
    provider_model_id BIGINT NOT NULL, endpoint VARCHAR(1024) NOT NULL, credential TEXT NOT NULL,
    model_version VARCHAR(128) NOT NULL, threshold DOUBLE PRECISION NOT NULL, timeout_ms INTEGER NOT NULL
);
CREATE INDEX idx_review_services_org ON review_services(org_id);
-- 护栏自适应调参 M1(规划 v1.7 §6):事件身份 + 结构化分数 + 仲裁列(见 mysql/000025)。
-- sqlite 链:社区(27)与 overlay(24)链尾之上取 28。SQLite ADD COLUMN 一次一列。
ALTER TABLE guardrail_alert_logs ADD COLUMN event_id TEXT NULL;
ALTER TABLE guardrail_alert_logs ADD COLUMN scores TEXT NULL;
ALTER TABLE guardrail_alert_logs ADD COLUMN decision TEXT NULL;
ALTER TABLE guardrail_alert_logs ADD COLUMN decided_by INTEGER NULL;
ALTER TABLE guardrail_alert_logs ADD COLUMN decided_by_name TEXT NULL;
ALTER TABLE guardrail_alert_logs ADD COLUMN decided_at DATETIME NULL;
ALTER TABLE guardrail_alert_logs ADD COLUMN decision_note TEXT NULL;
CREATE INDEX IF NOT EXISTS idx_guardrail_alert_logs_event ON guardrail_alert_logs(event_id);

ALTER TABLE compliance_incidents ADD COLUMN event_id TEXT NULL;
CREATE INDEX IF NOT EXISTS idx_compliance_incidents_event ON compliance_incidents(event_id);
-- UsageLog model parity for SQLite (round-13 authorization). The squashed
-- init (000001, historical, byte-identical) predates 21 model columns and
-- types created_at as TEXT, which the sqlite driver cannot scan back into
-- the model's time.Time (confirmed drift class). SQLite cannot ALTER a
-- column type, so this migration performs the official table-rebuild
-- procedure: new table carries every current column (parity columns from the
-- PostgreSQL chain 000070-000077 + guardrail_truncated from 000003) with
-- created_at as DATETIME; existing rows are copied; indexes recreated.
CREATE TABLE usage_logs_new (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id        TEXT NOT NULL,
    api_key_id        INTEGER REFERENCES api_keys(id) ON DELETE SET NULL,
    provider_id       INTEGER REFERENCES providers(id) ON DELETE SET NULL,
    route_type        TEXT NOT NULL,
    model_requested   TEXT NOT NULL,
    model_used        TEXT NOT NULL,
    input_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens     INTEGER NOT NULL DEFAULT 0,
    cost              REAL NOT NULL DEFAULT 0,
    billable_cost     REAL NOT NULL DEFAULT 0,
    latency_ms        INTEGER NOT NULL DEFAULT 0,
    first_token_ms    INTEGER,
    status_code       INTEGER NOT NULL,
    error_type        TEXT,
    error_message     TEXT,
    upstream_status   INTEGER,
    upstream_error_code TEXT,
    upstream_error_type TEXT,
    upstream_error_param TEXT,
    error_stage       TEXT,
    attempts          TEXT,
    currency          TEXT NOT NULL DEFAULT 'CNY',
    team_id           INTEGER REFERENCES teams(id) ON DELETE SET NULL,
    user_message      TEXT,
    model_response    TEXT,
    fallback_count    INTEGER NOT NULL DEFAULT 0,
    retry_count       INTEGER NOT NULL DEFAULT 0,
    guardrail_triggered INTEGER DEFAULT 0,
    guardrail_rule    TEXT,
    guardrail_truncated INTEGER NOT NULL DEFAULT 0,
    cache_hit         INTEGER NOT NULL DEFAULT 0,
    agent_type        TEXT,
    security_events   TEXT DEFAULT '[]',
    org_id            INTEGER REFERENCES organizations(id),
    reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    session_id        TEXT,
    template_id       INTEGER,
    image_count       INTEGER,
    image_size        TEXT,
    image_quality     TEXT,
    system_tokens     INTEGER,
    history_tokens    INTEGER,
    question_tokens   INTEGER,
    tool_tokens       INTEGER,
    tool_output_tokens INTEGER,
    context_window    INTEGER,
    context_utilization_bp INTEGER,
    analysis_flags    INTEGER,
    context_snapshot  TEXT,
    created_at        DATETIME NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO usage_logs_new (id, request_id, api_key_id, provider_id, route_type, model_requested,
    model_used, input_tokens, output_tokens, cost, latency_ms, first_token_ms, status_code,
    error_type, currency, team_id, user_message, model_response, fallback_count, retry_count,
    guardrail_triggered, guardrail_rule, guardrail_truncated, cache_hit, agent_type, security_events,
    org_id, reasoning_tokens, cache_read_tokens, session_id, created_at)
SELECT id, request_id, api_key_id, provider_id, route_type, model_requested,
    model_used, input_tokens, output_tokens, cost, latency_ms, first_token_ms, status_code,
    error_type, currency, team_id, user_message, model_response, fallback_count, retry_count,
    guardrail_triggered, guardrail_rule, guardrail_truncated, cache_hit, agent_type, security_events,
    org_id, reasoning_tokens, cache_read_tokens, session_id, created_at FROM usage_logs;
DROP TABLE usage_logs;
ALTER TABLE usage_logs_new RENAME TO usage_logs;
CREATE INDEX IF NOT EXISTS idx_usage_logs_api_key_id ON usage_logs(api_key_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_provider_id ON usage_logs(provider_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_created_at ON usage_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_usage_logs_model_requested ON usage_logs(model_requested);
CREATE INDEX IF NOT EXISTS idx_usage_logs_currency ON usage_logs(currency);
CREATE INDEX IF NOT EXISTS idx_usage_logs_team_id ON usage_logs(team_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_fallback ON usage_logs(fallback_count) WHERE fallback_count > 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_retry ON usage_logs(retry_count) WHERE retry_count > 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_guardrail ON usage_logs(guardrail_triggered) WHERE guardrail_triggered = 1;
CREATE INDEX IF NOT EXISTS idx_usage_logs_cache_hit ON usage_logs(cache_hit) WHERE cache_hit = 1;
CREATE INDEX IF NOT EXISTS idx_usage_logs_session_id ON usage_logs(session_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_agent_type ON usage_logs(agent_type) WHERE agent_type IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_usage_logs_org_id ON usage_logs(org_id);
CREATE INDEX IF NOT EXISTS idx_usage_logs_status_code ON usage_logs(status_code);
CREATE INDEX IF NOT EXISTS idx_usage_logs_error_type ON usage_logs(error_type) WHERE error_type IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_usage_logs_template_id ON usage_logs(template_id);
-- B5 (2026-10-14): singleton row for the page-configured SSRF internal
-- allowlist override (sqlite/dev dialect). Same semantics as postgres
-- 000081: presence overrides env/YAML; '[]' is explicit strict.
CREATE TABLE IF NOT EXISTS ssrf_allowlist_configs (
    id INTEGER PRIMARY KEY,
    cidrs TEXT NOT NULL,
    version INTEGER NOT NULL,
    removed BOOLEAN NOT NULL DEFAULT FALSE,
    updated_by INTEGER NOT NULL DEFAULT 0,
    updated_by_name TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- F34: stable idempotency key for billing events (see postgres/000082).
ALTER TABLE usage_logs ADD COLUMN event_id TEXT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_logs_event_id ON usage_logs(event_id);
-- U-08/U-12: admin-panel composite indexes (SQLite deployments are
-- small-scale; index build cost is trivial).
CREATE INDEX IF NOT EXISTS idx_usage_logs_org_created ON usage_logs (org_id, created_at);
CREATE INDEX IF NOT EXISTS idx_usage_logs_team_created ON usage_logs (team_id, created_at);
CREATE INDEX IF NOT EXISTS idx_usage_logs_model_created ON usage_logs (model_requested, created_at);
CREATE INDEX IF NOT EXISTS idx_guardrail_alert_logs_org_created ON guardrail_alert_logs (org_id, created_at);
-- 补齐 APIKey 模型的密钥来源和计费倍率字段（原 009；列已由 014 的
-- api_keys_rebuild 携带——SQLite 无 ADD COLUMN IF NOT EXISTS，扁平快照中
-- 保留一处即可）。
-- Schema parity catch-up: sqlite short chain (consolidated baseline) is
-- missing almost the same objects as mysql — everything only the postgres
-- chain received (pg 000054–000078). Diffed via PRAGMA table_info against a
-- fresh postgres-87 deployment; see mysql/000012_schema_parity for the method.
-- Scope differs from mysql in one point: api_keys.price_multiplier /
-- key_source / source_vendor were already folded into sqlite's consolidated
-- 000001 and are NOT re-added here.
--
-- pg-only artifacts (mcp_tool_call_logs_YYYY_MM partitions, _default) are
-- intentionally NOT replicated: sqlite uses mcp_tool_call_logs_archive.
-- SQLite supports partial indexes, so the soft-delete-aware uniques are
-- replicated verbatim from the postgres definitions.

-- ==== missing tables ====

-- VCR playback (pg 000069)
CREATE TABLE IF NOT EXISTS mock_fixtures (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_name TEXT NOT NULL,
    model         TEXT NOT NULL,
    request_hash  TEXT NOT NULL,
    response_body TEXT,
    stream_chunks TEXT,
    is_stream     INTEGER NOT NULL DEFAULT 0,
    created_at    DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at    DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX IF NOT EXISTS mock_fixtures_lookup ON mock_fixtures (request_hash, model);
CREATE INDEX IF NOT EXISTS mock_fixtures_provider ON mock_fixtures (provider_name);

-- SSO identity providers + users SSO columns (pg 000054)
CREATE TABLE IF NOT EXISTS sso_providers (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    name              TEXT NOT NULL,
    type              TEXT NOT NULL DEFAULT 'oidc',
    issuer            TEXT NOT NULL,
    client_id         TEXT NOT NULL,
    client_secret     TEXT NOT NULL,
    scopes            TEXT DEFAULT 'openid profile email',
    default_org_id    INTEGER REFERENCES organizations(id),
    default_role_id   INTEGER REFERENCES roles(id),
    auto_create       INTEGER NOT NULL DEFAULT 1,
    redirect_base_url TEXT,
    auth_url          TEXT,
    token_url         TEXT,
    userinfo_url      TEXT,
    enabled           INTEGER NOT NULL DEFAULT 1,
    created_at        DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at        DATETIME NOT NULL DEFAULT (datetime('now'))
);
-- (users.sso_provider_id/sso_id 由 014 的 users_rebuild 携带；此处不重复
-- ADD COLUMN——SQLite 无 IF NOT EXISTS。)
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_sso
    ON users(sso_provider_id, sso_id)
    WHERE sso_id IS NOT NULL AND sso_id != '' AND deleted_at IS NULL;

-- Scoped personal access tokens (pg 000074)
CREATE TABLE IF NOT EXISTS pat_tokens (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id      INTEGER NOT NULL,
    name         TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    scopes       TEXT NOT NULL,
    status       INTEGER NOT NULL DEFAULT 1,
    expires_at   DATETIME NOT NULL,
    last_used_at DATETIME,
    created_at   DATETIME NOT NULL DEFAULT (datetime('now')),
    revoked_at   DATETIME
);
CREATE INDEX IF NOT EXISTS idx_pat_tokens_user_id ON pat_tokens (user_id);

-- Prompt templates (pg 000068)
CREATE TABLE IF NOT EXISTS prompt_templates (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT NOT NULL,
    description      TEXT,
    system_prompt    TEXT NOT NULL DEFAULT '',
    variables_schema TEXT,
    few_shot         TEXT,
    tool_defs        TEXT,
    target_format    TEXT NOT NULL DEFAULT 'auto',
    status           INTEGER NOT NULL DEFAULT 1,
    version          INTEGER NOT NULL DEFAULT 1,
    org_id           INTEGER,
    created_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at       DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS prompt_templates_name_key
    ON prompt_templates (name) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_prompt_templates_deleted_at ON prompt_templates (deleted_at);

-- Provider guard alert rules (pg 000066)
CREATE TABLE IF NOT EXISTS provider_guard_alert_rules (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id           INTEGER,
    provider_name    TEXT NOT NULL DEFAULT '',
    model_name       TEXT NOT NULL DEFAULT '',
    limit_type       TEXT NOT NULL DEFAULT '',
    channels         TEXT NOT NULL DEFAULT '[]',
    cooldown_seconds INTEGER NOT NULL DEFAULT 300,
    enabled          INTEGER NOT NULL DEFAULT 1,
    last_triggered_at DATETIME,
    created_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at       DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_pgar_org_enabled ON provider_guard_alert_rules (org_id, enabled);

-- ==== missing columns ====

-- DataLens context-window metrics (pg 000073), hourly + daily

-- ==== missing seeds: system roles ====
INSERT INTO roles (name, display_name, is_system, created_at)
SELECT 'admin', 'Administrator', 1, datetime('now')
WHERE NOT EXISTS (SELECT 1 FROM roles WHERE name = 'admin');
INSERT INTO roles (name, display_name, is_system, created_at)
SELECT 'member', 'Member', 1, datetime('now')
WHERE NOT EXISTS (SELECT 1 FROM roles WHERE name = 'member');
INSERT INTO roles (name, display_name, is_system, created_at)
SELECT 'viewer', 'Viewer', 1, datetime('now')
WHERE NOT EXISTS (SELECT 1 FROM roles WHERE name = 'viewer');
-- Agent 工具集 M2:变化告警规则(docs/plans/2026-10-28-agent-toolset-m2.md)(SQLite 方言)。
-- org_id NULL = 全局回退;event_types CSV;channels JSON 存 TEXT;规则级冷却。
CREATE TABLE IF NOT EXISTS agent_toolset_alert_rules (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER,
    event_types TEXT NOT NULL DEFAULT '',
    channels TEXT NOT NULL DEFAULT '[]',
    cooldown_minutes INTEGER NOT NULL DEFAULT 5,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_triggered_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_tsar_org_enabled ON agent_toolset_alert_rules(org_id, enabled);

-- RBAC:告警规则管理动作(000027 guardrail_alert 体例;admin 全套,member/viewer 只读)。
INSERT OR IGNORE INTO role_permissions (role_id, action) VALUES
    ((SELECT id FROM roles WHERE name = 'admin'), 'toolset_alert:list'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'toolset_alert:create'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'toolset_alert:update'),
    ((SELECT id FROM roles WHERE name = 'admin'), 'toolset_alert:delete'),
    ((SELECT id FROM roles WHERE name = 'member'), 'toolset_alert:list'),
    ((SELECT id FROM roles WHERE name = 'viewer'), 'toolset_alert:list');
-- M3b 工具维度日聚合表补齐 sqlite 链（pg 000089+000091 合并建表，含 disappeared_count）。
-- 与 mysql 000016 同理：表跨方言存在，聚合 SQL 的 PG-only 是 U-11 的已知限制。
-- SQLite 支持表达式索引，唯一 upsert 目标与 PG 相同直接 COALESCE。
CREATE TABLE datalens_tool_daily_metrics (
    id                       INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id                   INTEGER NOT NULL,
    day_bucket               TEXT NOT NULL,
    api_key_id               INTEGER,
    tool_name                TEXT NOT NULL,
    mcp_calls                INTEGER NOT NULL DEFAULT 0,
    mcp_errors               INTEGER NOT NULL DEFAULT 0,
    mcp_blocked              INTEGER NOT NULL DEFAULT 0,
    total_duration_ms        INTEGER NOT NULL DEFAULT 0,
    duration_samples         INTEGER NOT NULL DEFAULT 0,
    first_seen_count         INTEGER NOT NULL DEFAULT 0,
    definition_changed_count INTEGER NOT NULL DEFAULT 0,
    disappeared_count        INTEGER NOT NULL DEFAULT 0,
    created_at               DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_dtdm_upsert ON datalens_tool_daily_metrics (org_id, COALESCE(api_key_id, -1), day_bucket, tool_name);
CREATE INDEX idx_dtdm_org_day ON datalens_tool_daily_metrics (org_id, day_bucket);
CREATE INDEX idx_dtdm_tool_day ON datalens_tool_daily_metrics (org_id, tool_name, day_bucket);
-- U-08 follow-up: the fallback composite (fallback_count, created_at) only
-- landed on MySQL (000008); the admin usage list (has_fallback=true) filters
-- created_at >= ? AND fallback_count > 0 on every dialect. 000018 is
-- reserved for the commercial overlay's insights migration — the community
-- sqlite chain skips it. SQLite deployments are small-scale; index build
-- cost is trivial.
CREATE INDEX IF NOT EXISTS idx_usage_logs_fallback_created ON usage_logs (fallback_count, created_at);
ALTER TABLE usage_logs ADD COLUMN cache_creation_tokens INTEGER NOT NULL DEFAULT 0;
-- API key time-window control (docs/design/api-key-time-window-control.md):
-- JSON policy {"tz":"Asia/Shanghai","windows":[{"days":[1,5],"start":"09:00","end":"18:00"}]};
-- null/empty = unrestricted.
ALTER TABLE api_keys ADD COLUMN allowed_time_windows TEXT;
ALTER TABLE usage_logs ADD COLUMN service_tier VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE usage_logs ADD COLUMN tools_used JSON;
-- 000116: per-user token version. Bumping it (password change, privilege loss,
-- disablement) revokes every admin JWT issued to the user before the bump —
-- including the copies the auto-refresh keeps alive. Session revocation, audit #15.
ALTER TABLE users ADD COLUMN token_version INTEGER NOT NULL DEFAULT 0;
-- 套餐账号池：一个 provider 下挂多把上游 Key（Coding / Token Plan 企业共享，
-- docs/design/coding-token-plan-pool.md §4）。sqlite 链尾 122 → 123。
CREATE TABLE IF NOT EXISTS provider_accounts (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_id      INTEGER NOT NULL,
    name             TEXT NOT NULL,
    api_key          TEXT NOT NULL,
    key_prefix       TEXT NOT NULL DEFAULT '',
    key_fingerprint  TEXT NOT NULL DEFAULT '',
    weight           INTEGER NOT NULL DEFAULT 100,
    priority         INTEGER NOT NULL DEFAULT 1,
    status           INTEGER NOT NULL DEFAULT 1,
    plan_tier        TEXT NOT NULL DEFAULT '',
    quota_config     TEXT NOT NULL DEFAULT '{}',
    extra_headers    TEXT NOT NULL DEFAULT '{}',
    cooldown_until   DATETIME NULL,
    cooldown_reason  TEXT NOT NULL DEFAULT '',
    cooldown_detail  TEXT NOT NULL DEFAULT '',
    last_used_at     DATETIME NULL,
    created_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    deleted_at       DATETIME NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_provider_accounts_provider_name
    ON provider_accounts (provider_id, name);
CREATE INDEX IF NOT EXISTS idx_provider_accounts_provider_status
    ON provider_accounts (provider_id, status);
CREATE INDEX IF NOT EXISTS idx_provider_accounts_fingerprint
    ON provider_accounts (provider_id, key_fingerprint);

ALTER TABLE usage_logs ADD COLUMN provider_account_id INTEGER NULL;
ALTER TABLE usage_logs ADD COLUMN plan_overflow INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_logs ADD COLUMN affinity_hit INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_usage_logs_provider_account_id
    ON usage_logs (provider_account_id);
-- Track the originating plan-pool provider on overflowed usage rows so
-- multi-pool models attribute pay-as-you-go overflow accurately.
ALTER TABLE usage_logs ADD COLUMN plan_overflow_from_provider_id INTEGER NULL;
ALTER TABLE provider_models ADD COLUMN modality VARCHAR(24) NOT NULL DEFAULT '';
ALTER TABLE datalens_hourly_metrics ADD COLUMN cache_creation_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE datalens_hourly_metrics ADD COLUMN tiered_requests INT NOT NULL DEFAULT 0;
ALTER TABLE datalens_hourly_metrics ADD COLUMN tool_requests INT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN cache_creation_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN tiered_requests INT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN tool_requests INT NOT NULL DEFAULT 0;
-- 000117: nothing to do on SQLite. The PostgreSQL chain repairs organizations_id_seq,
-- which its explicit-id seed in migration 000047 left behind; SQLite derives the next
-- rowid from the largest one in the table (AUTOINCREMENT keeps sqlite_sequence at it),
-- so a seeded row cannot cause a duplicate key here. The version exists so the three
-- chains keep the same tail.
SELECT 1;
ALTER TABLE usage_logs ADD COLUMN cache_discount DECIMAL(16,8);
ALTER TABLE usage_logs ADD COLUMN cache_creation_1h_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE datalens_hourly_metrics ADD COLUMN prompt_cache_input_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN prompt_cache_input_tokens BIGINT NOT NULL DEFAULT 0;
-- 1. Backfill missing org_id on historical budget_snapshots rows so org-scoped
-- admins can query BudgetHistory.
UPDATE budget_snapshots
SET org_id = (SELECT org_id FROM teams WHERE teams.id = budget_snapshots.target_id)
WHERE target_type = 'team' AND org_id IS NULL;

UPDATE budget_snapshots
SET org_id = (SELECT org_id FROM api_keys WHERE api_keys.id = budget_snapshots.target_id)
WHERE target_type = 'key' AND org_id IS NULL;

UPDATE budget_snapshots
SET org_id = target_id
WHERE target_type = 'org' AND org_id IS NULL;

-- 2. Recompute historical spent on the customer-billable basis from usage_logs
-- whenever matching rows exist (preserving older snapshots whose usage_logs
-- have already been purged). Matches monthly (YYYY-MM), daily (YYYY-MM-DD),
-- and ISO-8601 weekly (YYYY-Www via each ISO week's Thursday).
UPDATE budget_snapshots
SET spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.api_key_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
)
WHERE target_type = 'key'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.api_key_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
  );

UPDATE budget_snapshots
SET spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.team_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
)
WHERE target_type = 'team'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.team_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
  );

UPDATE budget_snapshots
SET spent = (
    SELECT COALESCE(SUM(CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END), 0)
    FROM usage_logs u
    WHERE u.org_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
)
WHERE target_type = 'org'
  AND EXISTS (
    SELECT 1 FROM usage_logs u
    WHERE u.org_id = budget_snapshots.target_id
      AND (
          (LENGTH(budget_snapshots.period_key) = 7 AND substr(u.created_at, 1, 7) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 10 AND substr(u.created_at, 1, 10) = budget_snapshots.period_key)
          OR (LENGTH(budget_snapshots.period_key) = 8 AND strftime('%Y', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) || '-W' || printf('%02d', (CAST(strftime('%j', date(substr(u.created_at, 1, 10), '-3 days', 'weekday 4')) AS INTEGER) + 6) / 7) = budget_snapshots.period_key)
      )
  );
ALTER TABLE datalens_hourly_metrics ADD COLUMN total_billable_cost REAL NOT NULL DEFAULT 0;
ALTER TABLE datalens_daily_metrics ADD COLUMN total_billable_cost REAL NOT NULL DEFAULT 0;
-- usage_logs.request_id 精确检索索引（sqlite 链尾 123 → 124）。
CREATE INDEX IF NOT EXISTS idx_usage_logs_request_id
    ON usage_logs (request_id);
-- 实体行为基线与自适应防护 M1（docs/plans/2026-11-19-behavior-baseline-defense.md §5.2/§7，冻结 v4.0）。
-- sqlite 链独立编号；与 mysql 000019 / postgres 000096 同形。SQLite 的 ON CONFLICT (列) DO UPDATE
-- 支持简单列冲突目标，幂等 upsert 与 PG 同式（经 internal/behavior 方言分支）。
CREATE TABLE behavior_rollups (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    entity_type  TEXT NOT NULL,
    entity_id    INTEGER NOT NULL,
    metric       TEXT NOT NULL,
    granularity  TEXT NOT NULL DEFAULT 'hour',
    bucket_ts    DATETIME NOT NULL,
    value_num    REAL NULL,
    value_den    REAL NULL,
    value_hist   TEXT NULL,
    sample_count INTEGER NOT NULL DEFAULT 0,
    updated_at   DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_behavior_rollups_upsert ON behavior_rollups (entity_type, entity_id, metric, bucket_ts);
CREATE INDEX idx_behavior_rollups_cleanup ON behavior_rollups (granularity, bucket_ts);
CREATE INDEX idx_behavior_rollups_entity ON behavior_rollups (entity_type, entity_id, metric, bucket_ts);

CREATE TABLE behavior_baselines (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    entity_type   TEXT NOT NULL,
    entity_id     INTEGER NOT NULL,
    metric        TEXT NOT NULL,
    bucket_key    TEXT NOT NULL,
    p50           REAL NOT NULL DEFAULT 0,
    p90           REAL NOT NULL DEFAULT 0,
    p99           REAL NOT NULL DEFAULT 0,
    ewma          REAL NOT NULL DEFAULT 0,
    ewma_var      REAL NOT NULL DEFAULT 0,
    obs_count     INTEGER NOT NULL DEFAULT 0,
    window_start  DATETIME NOT NULL,
    window_end    DATETIME NOT NULL,
    model_version INTEGER NOT NULL DEFAULT 1,
    computed_at   DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_behavior_baselines_upsert ON behavior_baselines (entity_type, entity_id, metric, bucket_key);

CREATE TABLE behavior_job_locks (
    job         TEXT PRIMARY KEY,
    owner_token TEXT NOT NULL,
    fence       INTEGER NOT NULL DEFAULT 1,
    lease_until DATETIME NOT NULL
);

CREATE TABLE behavior_seen_categories (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    entity_type   TEXT NOT NULL,
    entity_id     INTEGER NOT NULL,
    kind          TEXT NOT NULL,
    category      TEXT NOT NULL,
    first_seen_at DATETIME NOT NULL,
    last_seen_at  DATETIME NOT NULL
);
CREATE UNIQUE INDEX idx_behavior_seen_upsert ON behavior_seen_categories (entity_type, entity_id, kind, category);
CREATE INDEX idx_behavior_seen_gc ON behavior_seen_categories (last_seen_at);
-- 行为基线防护 M2（规划冻结 v4.0 §5.9/§7）。sqlite 链独立编号；与 mysql 000020 /
-- postgres 000097 同形。
CREATE TABLE behavior_anomalies (
    id                     INTEGER PRIMARY KEY AUTOINCREMENT,
    event_fingerprint      TEXT NOT NULL,
    merge_bucket           INTEGER NOT NULL,
    entity_type            TEXT NOT NULL,
    entity_id              INTEGER NOT NULL,
    org_id                 INTEGER,
    score                  REAL NOT NULL DEFAULT 0,
    score_peak             REAL NOT NULL DEFAULT 0,
    band                   TEXT NOT NULL DEFAULT 'suspicious',
    dimensions             TEXT NULL,
    baseline_model_version INTEGER NOT NULL DEFAULT 1,
    first_seen_at          DATETIME NOT NULL,
    last_hit_at            DATETIME NOT NULL,
    hit_count              INTEGER NOT NULL DEFAULT 1,
    window_start           DATETIME NOT NULL,
    window_end             DATETIME NOT NULL,
    prev_event_id          INTEGER,
    status                 TEXT NOT NULL DEFAULT 'open',
    closed_reason          TEXT,
    decided_by             TEXT,
    created_at             DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at             DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_behavior_anomalies_dedup ON behavior_anomalies (event_fingerprint, merge_bucket);
CREATE INDEX idx_behavior_anomalies_sweep ON behavior_anomalies (status, last_hit_at);
CREATE INDEX idx_behavior_anomalies_entity ON behavior_anomalies (entity_type, entity_id, status);

CREATE TABLE behavior_tolerances (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    entity_type      TEXT NOT NULL,
    entity_id        INTEGER NOT NULL,
    metric           TEXT NOT NULL,
    multiplier       REAL NOT NULL DEFAULT 1,
    last_feedback_at DATETIME NOT NULL,
    created_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at       DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_behavior_tolerances_upsert ON behavior_tolerances (entity_type, entity_id, metric);
-- 行为指纹候选库(M3 反馈闭环,冻结 v4.0 §5.6/D10):confirmed 异常产出候选
-- (命中维度组合+取值模板),人在环复核——审批不自动生效(observe-only 纪律)。
-- sqlite 链:清越社区(26)与 overlay(24)链尾。
CREATE TABLE behavior_fingerprints (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    entity_type    TEXT NOT NULL,
    entity_id      INTEGER NOT NULL,
    dimension_set  TEXT NOT NULL,
    template       TEXT NOT NULL,
    source_event_id INTEGER,
    hit_count      INTEGER NOT NULL DEFAULT 1,
    status         TEXT NOT NULL DEFAULT 'candidate',
    decided_by     TEXT,
    created_at     DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at     DATETIME NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_behavior_fps_dedupe ON behavior_fingerprints (entity_type, entity_id, dimension_set);
CREATE INDEX idx_behavior_fps_status ON behavior_fingerprints (status);
-- 模型审核并入提示词注入规则（对照 postgres 000103）：只开模型判据。
UPDATE guardrail_rules
SET type = 'prompt_injection',
    config = json_set(
        COALESCE(config, '{}'),
        '$.rule_detection', json_object('enabled', json('false')),
        '$.model_review', json_object(
            'enabled', json('true'),
            'service_id', COALESCE(json_extract(config, '$.service_id'), 0),
            'incomplete', COALESCE(json_extract(config, '$.incomplete'), 'allow_alert'),
            'on_rule_hit', 'run'
        )
    )
WHERE type = 'model_review';
ALTER TABLE guard_ingest_tokens ADD COLUMN api_key_id BIGINT;
