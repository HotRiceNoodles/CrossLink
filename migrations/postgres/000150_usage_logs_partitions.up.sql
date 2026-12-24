-- usage_logs：表是空的时候，在这里就按月分区。
--
-- 为什么分区：按月整块地删（DROP PARTITION）是保留期的前提，按时间查也能只扫相关
-- 的月份。全新安装时这张表是空的，转换在一瞬间完成，所以放在迁移里做。
--
-- 表里已经有行的不在这里转（升级到的部署）：复制要花时间，不能占着启动迁移和
-- 排他锁。留给运维在维护窗口里跑：
--     crosslink -partition-usage-logs
-- 它建出来的表和这里的一模一样（internal/usagepart 的用例逐项比对）。
--
-- 分区的约定：
--   * 按 created_at 分区，一个月一个分区，按 UTC 的自然月算，边界写成带时区的时刻
--     （'… 00:00:00+00'）——不随统计时区变；
--   * 名字 usage_logs_YYYY_MM；范围外的行落进 usage_logs_default；
--   * 一开始建上个月到今后 6 个月，网关每天续期。
--
-- 分区表上的主键和唯一索引必须包含分区键，所以：
--   * 主键从 (id) 变成 (id, created_at)；
--   * event_id 的唯一索引从 (event_id) 变成 (event_id, created_at)。幂等重放靠的是
--     (event_id, created_at) 两个都不变，所以事件的时间在产生时就定下来、跟着 WAL
--     一起落盘（service.UsageEntry.EventTime）。
-- 其余索引、外键、默认值、序列都照原样带到新表上，名字不变。

DO $convert$
DECLARE
    old CONSTANT text := 'usage_logs_before_partitions';
    indexes text[];
    fks text[];
    first date;    -- 上个月的 1 号（UTC）
    last date;     -- 今后第 6 个月的 1 号（UTC）
    m date;
    name text;
    i text;
BEGIN
    IF to_regclass('usage_logs') IS NULL THEN
        RETURN;
    END IF;
    IF (SELECT c.relkind FROM pg_class c WHERE c.oid = to_regclass('usage_logs')) <> 'r' THEN
        RETURN;    -- 已经是分区表
    END IF;
    IF EXISTS (SELECT 1 FROM usage_logs) THEN
        RAISE NOTICE 'usage_logs holds rows and is left as it is; partition it with: crosslink -partition-usage-logs';
        RETURN;
    END IF;

    -- 先记下表的样子：改了名字之后定义里写的就是新名字了。
    -- 主键和 event_id 的唯一索引不记，它们要换一种建法。
    SELECT array_agg(indexdef ORDER BY indexname) INTO indexes
    FROM pg_indexes
    WHERE schemaname = current_schema()
      AND tablename = 'usage_logs'
      AND indexname NOT IN ('usage_logs_pkey', 'idx_usage_logs_event_id');
    SELECT array_agg(conname || ' ' || pg_get_constraintdef(oid) ORDER BY conname) INTO fks
    FROM pg_constraint
    WHERE conrelid = 'usage_logs'::regclass AND contype = 'f';

    EXECUTE 'ALTER TABLE usage_logs RENAME TO ' || old;
    EXECUTE format('CREATE TABLE usage_logs (LIKE %I INCLUDING DEFAULTS INCLUDING CONSTRAINTS) PARTITION BY RANGE (created_at)', old);
    -- 序列原先归旧表所有：改归新表，旧表删掉时它才不会跟着没了。
    EXECUTE 'ALTER SEQUENCE usage_logs_id_seq OWNED BY usage_logs.id';
    EXECUTE format('DROP TABLE %I', old);
    -- 旧表删掉之后名字才腾得出来：主键仍叫 usage_logs_pkey。
    EXECUTE 'ALTER TABLE usage_logs ADD PRIMARY KEY (id, created_at)';
    EXECUTE 'CREATE UNIQUE INDEX idx_usage_logs_event_id_created_at ON usage_logs(event_id, created_at)';

    FOREACH i IN ARRAY indexes LOOP
        EXECUTE i;
    END LOOP;
    FOREACH i IN ARRAY fks LOOP
        EXECUTE format('ALTER TABLE usage_logs ADD CONSTRAINT %s', i);
    END LOOP;

    first := (date_trunc('month', now() AT TIME ZONE 'UTC') - interval '1 month')::date;
    last := (date_trunc('month', now() AT TIME ZONE 'UTC') + interval '6 months')::date;
    FOR m IN SELECT generate_series(first, last, interval '1 month')::date LOOP
        name := 'usage_logs_' || to_char(m, 'YYYY_MM');
        EXECUTE format('CREATE TABLE %I PARTITION OF usage_logs FOR VALUES FROM (''%s 00:00:00+00'') TO (''%s 00:00:00+00'')',
            name, to_char(m, 'YYYY-MM-DD'), to_char((m + interval '1 month')::date, 'YYYY-MM-DD'));
    END LOOP;
    EXECUTE 'CREATE TABLE usage_logs_default PARTITION OF usage_logs DEFAULT';
END
$convert$;
