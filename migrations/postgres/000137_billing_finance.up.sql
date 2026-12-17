-- 账务：上游请求号、月度账单、供应商账单导入。
-- postgres 链尾 136 → 137，与 overlay 保留区间（106–110、126）无交集。
-- 表建在社区链：对账要按 usage_logs 逐笔找行；管理接口在商业 overlay、按 Pro 档位放行。

-- 上游请求号：网关转发的每个上游响应带回来的请求号（x-request-id 一类），供应商
-- 账单逐笔对账的键。空串 = 上游没给，或这一行写在采集之前；响应缓存命中与网关侧
-- 拒绝的行没有上游调用，也是空串。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS upstream_request_id VARCHAR(128) NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_usage_logs_upstream_request_id
    ON usage_logs (upstream_request_id) WHERE upstream_request_id <> '';

-- 月度账单：一张快照，金额在生成时从 usage_logs 汇总后固定下来，之后的补账不改它。
-- org_id = 0 是不带组织的用量（单租户整实例）；企业版里每个组织各出各的账。
-- period 按统计时区（stats_timezone）的日历月，边界是 started_at / ended_at。
-- status：draft 可反复重出；confirmed 锁定；void 是已确认后的作废，留痕不删。
-- 同一组织同一期间只留一张未作废的账（idx_billing_statements_live）。
CREATE TABLE IF NOT EXISTS billing_statements (
    id              BIGSERIAL PRIMARY KEY,
    org_id          BIGINT NOT NULL DEFAULT 0,
    period          CHAR(7) NOT NULL,
    status          VARCHAR(16) NOT NULL DEFAULT 'draft',
    currency        CHAR(3) NOT NULL DEFAULT 'CNY',
    timezone        VARCHAR(64) NOT NULL DEFAULT 'UTC',
    started_at      TIMESTAMPTZ NOT NULL,
    ended_at        TIMESTAMPTZ NOT NULL,
    row_count       BIGINT NOT NULL DEFAULT 0,
    requests        BIGINT NOT NULL DEFAULT 0,
    error_requests  BIGINT NOT NULL DEFAULT 0,
    input_tokens    BIGINT NOT NULL DEFAULT 0,
    output_tokens   BIGINT NOT NULL DEFAULT 0,
    upstream_cost   DECIMAL(16,8) NOT NULL DEFAULT 0,
    billable_cost   DECIMAL(16,8) NOT NULL DEFAULT 0,
    -- 行项快照：按团队 / 项目 / 成本中心 / 模型 / 渠道各一组，元素见 model.StatementLine
    lines           JSONB NOT NULL DEFAULT '[]',
    generated_at    TIMESTAMPTZ NOT NULL,
    generated_by    BIGINT NOT NULL DEFAULT 0,
    confirmed_at    TIMESTAMPTZ,
    confirmed_by    BIGINT,
    voided_at       TIMESTAMPTZ,
    voided_by       BIGINT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_billing_statements_live
    ON billing_statements (org_id, period) WHERE status <> 'void';
CREATE INDEX IF NOT EXISTS idx_billing_statements_created ON billing_statements (created_at);

-- 供应商账单导入：一次导入一份账单，比对结果汇总在头上，逐行明细在
-- upstream_bill_lines。org_id / provider_id 记录导入时的范围：平台导入的没有组织
-- （org_id = 0），指定了渠道的只与该渠道的本地行比对。
CREATE TABLE IF NOT EXISTS upstream_bill_imports (
    id                    BIGSERIAL PRIMARY KEY,
    org_id                BIGINT NOT NULL DEFAULT 0,
    provider_id           BIGINT,
    period_label          VARCHAR(32) NOT NULL DEFAULT '',
    file_name             VARCHAR(255) NOT NULL,
    currency              CHAR(3) NOT NULL DEFAULT 'CNY',
    row_count             INT NOT NULL DEFAULT 0,
    parsed_count          INT NOT NULL DEFAULT 0,
    skipped_count         INT NOT NULL DEFAULT 0,
    date_from             TIMESTAMPTZ,
    date_to               TIMESTAMPTZ,
    bill_requests         BIGINT NOT NULL DEFAULT 0,
    bill_input_tokens     BIGINT NOT NULL DEFAULT 0,
    bill_output_tokens    BIGINT NOT NULL DEFAULT 0,
    bill_cost             DECIMAL(16,8) NOT NULL DEFAULT 0,
    local_requests        BIGINT NOT NULL DEFAULT 0,
    local_cost            DECIMAL(16,8) NOT NULL DEFAULT 0,
    matched_count         INT NOT NULL DEFAULT 0,
    matched_cost          DECIMAL(16,8) NOT NULL DEFAULT 0,
    token_mismatch_count  INT NOT NULL DEFAULT 0,
    cost_mismatch_count   INT NOT NULL DEFAULT 0,
    cost_diff             DECIMAL(16,8) NOT NULL DEFAULT 0,
    only_bill_count       INT NOT NULL DEFAULT 0,
    only_bill_cost        DECIMAL(16,8) NOT NULL DEFAULT 0,
    only_local_count      BIGINT NOT NULL DEFAULT 0,
    only_local_cost       DECIMAL(16,8) NOT NULL DEFAULT 0,
    -- 金额容差，基点（100 = 1%）；币种不同时只比 Token，不比金额
    tolerance_bp          INT NOT NULL DEFAULT 100,
    amount_compared       BOOLEAN NOT NULL DEFAULT false,
    status                VARCHAR(16) NOT NULL DEFAULT 'parsed',
    error                 VARCHAR(512) NOT NULL DEFAULT '',
    imported_by           BIGINT NOT NULL DEFAULT 0,
    imported_at           TIMESTAMPTZ NOT NULL,
    compared_at           TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_upstream_bill_imports_created ON upstream_bill_imports (imported_at);

CREATE TABLE IF NOT EXISTS upstream_bill_lines (
    id                  BIGSERIAL PRIMARY KEY,
    import_id           BIGINT NOT NULL REFERENCES upstream_bill_imports(id) ON DELETE CASCADE,
    line_no             INT NOT NULL,
    upstream_request_id VARCHAR(128) NOT NULL DEFAULT '',
    model               VARCHAR(255) NOT NULL DEFAULT '',
    usage_at            TIMESTAMPTZ,
    input_tokens        BIGINT NOT NULL DEFAULT 0,
    output_tokens       BIGINT NOT NULL DEFAULT 0,
    cost                DECIMAL(16,8) NOT NULL DEFAULT 0,
    -- matched | token_mismatch | cost_mismatch | only_bill | no_request_id | skipped
    match_status        VARCHAR(24) NOT NULL DEFAULT 'pending',
    usage_log_id        BIGINT,
    local_input_tokens  BIGINT NOT NULL DEFAULT 0,
    local_output_tokens BIGINT NOT NULL DEFAULT 0,
    local_cost          DECIMAL(16,8) NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_upstream_bill_lines_import ON upstream_bill_lines (import_id, match_status);
CREATE INDEX IF NOT EXISTS idx_upstream_bill_lines_rid
    ON upstream_bill_lines (import_id, upstream_request_id) WHERE upstream_request_id <> '';
