-- usage_logs：把按月分区的表并回普通表。
--
-- 分区之前的结构：主键 (id)，event_id 上一个单列唯一索引，其余索引和外键照旧。回到
-- 这个结构之后，更早的迁移才能照旧升上去（000082 要在 event_id 单列上建唯一索引，
-- 分区表上建不出来），这一版之前的二进制也才能照旧写用量行。
--
-- 并表要把每一行复制到新表上，行多时耗时，整个过程在一个事务里、持有表的排他锁：
-- 只在维护窗口里做。复制之后有两个检查，任何一个不过都整体回退、表还是分区表：
--   * ADD PRIMARY KEY (id)：同一行不会在两个月份分区里，除非 id 重复；
--   * event_id 的唯一索引：同一个事件不会有两行，除非 created_at 不同。
--
-- 表已经是普通表的（从未转过，或者已经并回去）什么都不做。运维用命令转的表如果
-- 还留着 usage_logs_legacy，那张表不动。
DO $convert$
DECLARE
    old CONSTANT text := 'usage_logs_before_partitions';
    indexes text[];
    fks text[];
    i text;
BEGIN
    IF to_regclass('usage_logs') IS NULL THEN
        RETURN;
    END IF;
    IF (SELECT c.relkind FROM pg_class c WHERE c.oid = to_regclass('usage_logs')) <> 'p' THEN
        RETURN;
    END IF;

    -- 先记下表的样子：改了名字之后定义里写的就是新名字了。
    -- 主键和 (event_id, created_at) 的唯一索引不记，它们要换回原来的建法。
    SELECT array_agg(indexdef ORDER BY indexname) INTO indexes
    FROM pg_indexes
    WHERE schemaname = current_schema()
      AND tablename = 'usage_logs'
      AND indexname NOT IN ('usage_logs_pkey', 'idx_usage_logs_event_id_created_at');
    SELECT array_agg(conname || ' ' || pg_get_constraintdef(oid) ORDER BY conname) INTO fks
    FROM pg_constraint
    WHERE conrelid = 'usage_logs'::regclass AND contype = 'f';

    EXECUTE 'ALTER TABLE usage_logs RENAME TO ' || old;
    EXECUTE format('CREATE TABLE usage_logs (LIKE %I INCLUDING DEFAULTS INCLUDING CONSTRAINTS)', old);
    -- 序列归新表：旧表（连同它的各月分区）删掉时它才不会跟着没了。
    EXECUTE 'ALTER SEQUENCE usage_logs_id_seq OWNED BY usage_logs.id';
    EXECUTE format('INSERT INTO usage_logs SELECT * FROM %I', old);
    EXECUTE format('DROP TABLE %I', old);
    -- 旧表删掉之后名字才腾得出来：主键仍叫 usage_logs_pkey。
    EXECUTE 'ALTER TABLE usage_logs ADD PRIMARY KEY (id)';
    EXECUTE 'CREATE UNIQUE INDEX idx_usage_logs_event_id ON usage_logs(event_id)';

    FOREACH i IN ARRAY indexes LOOP
        EXECUTE i;
    END LOOP;
    FOREACH i IN ARRAY fks LOOP
        EXECUTE format('ALTER TABLE usage_logs ADD CONSTRAINT %s', i);
    END LOOP;
END
$convert$;
