-- 用量计费明细：一次调用的成本拆到每个计量项，一行一项。
--
-- usage_logs 每次调用一行，只记成本总额（cost、billable_cost）和各 Token 数，从行上看不出
-- 每个数量按什么单价算出多少钱：语音合成、视频只有一笔总额，连计量都没记；缓存读写的
-- 折扣倍率是映射上的配置，行里没有快照。这张表补上这一层：
--   * 一行 = 一个计量项（输入、缓存读、缓存写、输出、图片张数、语音字符数、转写秒数、
--     视频、Responses 的内建工具调用）；数量为 0 的不写，失败的请求没有行；
--   * 两侧单价、两侧金额都记：供应商成本与客户计费金额；list_unit_price 是牌价——不算
--     缓存、计价规则、服务档位、命中倍率时的单价，没有牌价概念的分量留空；
--   * 归属只带四列（组织、密钥、模型、币种），是写入时的快照、无外键：用量行按保留期
--     删除之后，这张表仍能独立出账；
--   * 同一次调用的分量之和恒等于用量行的 cost 与 billable_cost（尾差记在金额最大的一行），
--     对不上的差额写成一行 meter = unattributed，对账时可见。
--
-- 这张表永久保留、不按月删，所以不做分区。主键 (event_id, line_no)：同一次调用重放时
-- 各行按主键冲突跳过（ON CONFLICT DO NOTHING），与 usage_logs 的幂等同一套做法。
-- 三个索引给按时间、按密钥、按组织的汇总；按计量项筛选走时间索引再过滤。
-- 回退见 down：只加法，不触及其它表。设计见商业仓 docs/design/usage-billing-lines.md。

CREATE TABLE IF NOT EXISTS usage_billing_lines (
    event_id            VARCHAR(36)    NOT NULL,
    line_no             SMALLINT       NOT NULL,
    created_at          TIMESTAMPTZ    NOT NULL,
    org_id              BIGINT         NOT NULL DEFAULT 0,
    api_key_id          BIGINT         NOT NULL DEFAULT 0,
    model_used          VARCHAR(128)   NOT NULL DEFAULT '',
    currency            CHAR(3)        NOT NULL,
    meter               VARCHAR(32)    NOT NULL,
    unit                VARCHAR(16)    NOT NULL,
    quantity            NUMERIC(20, 6) NOT NULL,
    supplier_unit_price NUMERIC(24, 10) NOT NULL,
    list_unit_price     NUMERIC(24, 10),
    customer_unit_price NUMERIC(24, 10) NOT NULL,
    supplier_amount     NUMERIC(18, 8) NOT NULL,
    customer_amount     NUMERIC(18, 8) NOT NULL,
    rules               JSONB,
    attrs               JSONB,
    CONSTRAINT usage_billing_lines_pkey PRIMARY KEY (event_id, line_no),
    CONSTRAINT usage_billing_lines_quantity_nonnegative CHECK (quantity >= 0)
);

CREATE INDEX IF NOT EXISTS idx_usage_billing_lines_created_at
    ON usage_billing_lines (created_at);
CREATE INDEX IF NOT EXISTS idx_usage_billing_lines_api_key_created
    ON usage_billing_lines (api_key_id, created_at);
CREATE INDEX IF NOT EXISTS idx_usage_billing_lines_org_created
    ON usage_billing_lines (org_id, created_at);
