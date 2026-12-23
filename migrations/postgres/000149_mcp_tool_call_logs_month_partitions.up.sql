-- mcp_tool_call_logs：把不是整月的月分区纠正为整月。
--
-- 分区续期函数在 2026-10-19 到 2026-12-22 之间这样建后面几个月的分区：从“运行那天的
-- 日期”起算一个月——19 号运行，一月的分区就是 1 月 19 日到 2 月 19 日。后果：
--   * 月初那些天没有自己的分区，行落进默认分区；其余的行进了名字对不上的分区；
--   * 查询无法按时间裁剪；
--   * 续期函数改正之后，它要建的整月分区和这些旧分区重叠，建不进去——每次启动、
--     每天都会报 "partition renewal failed"。
-- 续期函数本身已改正，但它不改已经建出来的分区，所以在这里纠正一次。
--
-- “整月”以会话时区为准。边界是日期字面量（迁移 000039 建最初 12 个分区时的写法），
-- 数据库按读它的那个会话的时区取零点。迁移器的连接和网关的连接带的是同一个时区
-- （统计时区），所以这里按会话时区取的零点，就是网关以后续期时用的零点。
--
-- 统计时区和建那 12 个分区时不一样了的部署也要纠正（全新安装是先跑迁移、后在向导里
-- 选时区；改过统计时区的部署同理）：那 12 个是按旧时区的整月，续期建的按新时区，
-- 月底重叠或者隔着几个钟头。只纠正续期建的那几个不够，新建的整月还是和旧的重叠，
-- 所以两种一起按会话时区重建。判断不看它们是在哪个时区建的，只看形状：起点是名字对应
-- 的那个月里的某一天，在某个时区里是零点；终点是下个月同一天的零点。两个边界在世界时
-- 里的钟点因此相同（跨夏令时切换的差一个钟头），日期相差 28 到 31 天：
--   * 那一天是 1 号——某个时区里的整月，迁移在另一个时区下建的；
--   * 是别的日子——续期函数建出来的那一种。
-- 名字是 mcp_tool_call_logs_YYYY_MM、边界已经是会话时区下整月的分区不动；形状对不上的
-- 判断不了，原样留着，并在数据库日志里告警。
--
-- 处理：
--   1. 把要重建的分区从父表上摘下来。空的直接删；有行的（2027 年 1 月之后才升级的
--      部署，或者按旧时区建的月份）先改名留下。
--   2. 默认分区里如果有落在这几个月里的行（月初那几天写进去的），把默认分区也先
--      摘下来。
--   3. 按会话时区的整月重建：这些分区名字对应的月份，加上留下来的行按会话时区落进去
--      的其他月份。
--   4. 把留下来的表里的行插回父表，父表按 created_at 把每一行送进它该在的月分区，
--      然后删掉那张表。
--   5. 把默认分区里落在这几个月里的行搬回月分区，再把默认分区挂回去。
--
-- 整个纠正在一个事务里跑；中途出任何意料之外的错，它原样回退，只在数据库日志里留
-- 一条告警——表还是升级前的样子，不影响启动。没有要重建的分区时什么都不做。
-- 锁与耗时：摘、建、挂分区时对父表和默认分区取排他锁，直到事务结束；留下来的分区里
-- 每一行都重插一遍。按旧时区建过的表，那 12 个分区里有行的都要搬（调用日志默认保留
-- 180 天）。
DO $repair$
DECLARE
    parent CONSTANT text := 'mcp_tool_call_logs';
    wrong text[] := '{}';        -- 要重建的月分区（名字）
    los timestamptz[] := '{}';   -- 与 wrong 一一对应：现在的下界
    his timestamptz[] := '{}';   -- 与 wrong 一一对应：现在的上界
    first date[] := '{}';        -- 与 wrong 一一对应：名字对应的那个月的 1 号
    kept text[] := '{}';         -- wrong 里有行、改名摘下来的表（名字）
    need date[] := '{}';         -- 需要有整月分区的月份（各月的 1 号）
    has_default boolean;
    part record;
    span record;
    b text[];
    lo timestamptz;
    hi timestamptz;
    m1 date;
    m2 date;
    tlo int;                     -- lo 在世界时里的钟点，零点起的秒数
    thi int;                     -- hi 的
    dlo date;                    -- 日期字面量写的是哪一天：按读它的时区是零点推回去
    dhi date;
    s int;
    ok boolean;
    i int;
    n bigint;
    name text;
    default_off boolean := false;
BEGIN
    BEGIN
        -- 找出边界不是会话时区下整月、形状却认得出来的月分区。
        FOR part IN
            SELECT c.relname AS name, pg_get_expr(c.relpartbound, c.oid) AS bound
            FROM pg_inherits i
            JOIN pg_class c ON c.oid = i.inhrelid
            JOIN pg_class p ON p.oid = i.inhparent
            WHERE p.relname = parent
              AND c.relname ~ '^mcp_tool_call_logs_[0-9]{4}_[0-9]{2}$'
            ORDER BY c.relname
        LOOP
            b := regexp_match(part.bound, 'FROM \(''([^'']+)''\) TO \(''([^'']+)''\)');
            m1 := make_date(substring(part.name from '_([0-9]{4})_[0-9]{2}$')::int,
                            substring(part.name from '_[0-9]{4}_([0-9]{2})$')::int, 1);
            m2 := (m1 + interval '1 month')::date;
            IF b IS NULL THEN
                RAISE WARNING '%: cannot read the bounds of partition % (%); left as it is',
                    parent, part.name, part.bound;
                CONTINUE;
            END IF;
            lo := b[1]::timestamptz;
            hi := b[2]::timestamptz;
            IF lo = m1::timestamptz AND hi = m2::timestamptz THEN
                CONTINUE;
            END IF;

            -- 两个边界是世界时里同一个钟点（跨夏令时切换的差一个钟头），都在 15 分钟的
            -- 整倍数上：时区的偏移都是 15 分钟的整倍数，零点才会落在这上面。
            tlo := extract(epoch from (lo AT TIME ZONE 'UTC')::time)::int;
            thi := extract(epoch from (hi AT TIME ZONE 'UTC')::time)::int;
            ok := tlo % 900 = 0 AND thi % 900 = 0 AND abs(tlo - thi) <= 7200;
            IF ok THEN
                -- 钟点离零点不超过 14 个钟头，日期字面量就是世界时的这一天；不然时区在
                -- 零点之前，是下一天。两个都可能时（10 到 14 点）各试一次。
                ok := false;
                FOREACH s IN ARRAY ARRAY[0, 1] LOOP
                    IF (s = 0 AND (tlo > 14 * 3600 OR thi > 14 * 3600))
                       OR (s = 1 AND (tlo < 10 * 3600 OR thi < 10 * 3600)) THEN
                        CONTINUE;
                    END IF;
                    dlo := (lo AT TIME ZONE 'UTC')::date + s;
                    dhi := (hi AT TIME ZONE 'UTC')::date + s;
                    -- 起点落在名字对应的月里，跨度 28 到 31 天——一个月的长度，也是续期函数
                    -- 建出来的那一种的跨度（Go 的 AddDate 把“1 月 31 日加一个月”进到
                    -- 3 月 3 日，这里是 2 月 28 日）。
                    IF dlo >= m1 AND dlo < m2 AND dhi - dlo BETWEEN 28 AND 31 THEN
                        ok := true;
                        EXIT;
                    END IF;
                END LOOP;
            END IF;
            IF NOT ok THEN
                RAISE WARNING '%: partition % is bounded by (%): neither its whole month nor the shape the renewal built; left as it is',
                    parent, part.name, part.bound;
                CONTINUE;
            END IF;
            wrong := wrong || part.name;
            los := los || lo;
            his := his || hi;
            first := first || m1;
        END LOOP;

        IF cardinality(wrong) = 0 THEN
            RETURN;
        END IF;

        -- 1. 从父表上摘下来。
        FOR i IN SELECT generate_subscripts(wrong, 1) LOOP
            name := wrong[i];
            need := need || first[i];
            EXECUTE format('SELECT count(*) FROM %I', name) INTO n;
            IF n = 0 THEN
                EXECUTE format('DROP TABLE %I', name);
            ELSE
                EXECUTE format('ALTER TABLE %I RENAME TO %I', name, name || '_misaligned');
                EXECUTE format('ALTER TABLE %I DETACH PARTITION %I', parent, name || '_misaligned');
                kept := kept || (name || '_misaligned');
                -- 留下来的行按会话时区落到别的月份的，那些月份也要有分区接。
                FOR span IN
                    SELECT date_trunc('month', m)::date AS m
                    FROM generate_series(date_trunc('month', los[i]),
                                         date_trunc('month', his[i] - interval '1 microsecond'),
                                         interval '1 month') AS m
                LOOP
                    IF span.m <> first[i] THEN
                        EXECUTE format('SELECT count(*) FROM %I WHERE created_at >= %L AND created_at < %L',
                            name || '_misaligned', span.m, (span.m + interval '1 month')::date) INTO n;
                        IF n > 0 THEN
                            need := need || span.m;
                        END IF;
                    END IF;
                END LOOP;
            END IF;
        END LOOP;

        -- 2. 默认分区里落在这几个月里的行要先挪出来，否则整月分区挂不上。
        has_default := to_regclass(parent || '_default') IS NOT NULL;
        IF has_default THEN
            FOR i IN SELECT generate_subscripts(need, 1) LOOP
                EXECUTE format('SELECT count(*) FROM %I WHERE created_at >= %L AND created_at < %L',
                    parent || '_default', need[i], (need[i] + interval '1 month')::date) INTO n;
                IF n > 0 THEN
                    EXECUTE format('ALTER TABLE %I DETACH PARTITION %I', parent, parent || '_default');
                    default_off := true;
                    EXIT;
                END IF;
            END LOOP;
        END IF;

        -- 3. 按会话时区的整月重建，与迁移 000039 和续期函数同一种写法。
        FOR i IN SELECT generate_subscripts(need, 1) LOOP
            EXECUTE format('CREATE TABLE IF NOT EXISTS %I PARTITION OF %I FOR VALUES FROM (%L) TO (%L)',
                parent || '_' || to_char(need[i], 'YYYY_MM'), parent,
                need[i], (need[i] + interval '1 month')::date);
        END LOOP;

        -- 4. 把行送回它们该在的月分区。
        FOR i IN SELECT generate_subscripts(kept, 1) LOOP
            EXECUTE format('INSERT INTO %I SELECT * FROM %I', parent, kept[i]);
            EXECUTE format('DROP TABLE %I', kept[i]);
        END LOOP;

        -- 5. 默认分区里的行搬回月分区，再把默认分区挂回去。
        IF default_off THEN
            FOR i IN SELECT generate_subscripts(need, 1) LOOP
                EXECUTE format('INSERT INTO %I SELECT * FROM %I WHERE created_at >= %L AND created_at < %L',
                    parent, parent || '_default', need[i], (need[i] + interval '1 month')::date);
                EXECUTE format('DELETE FROM %I WHERE created_at >= %L AND created_at < %L',
                    parent || '_default', need[i], (need[i] + interval '1 month')::date);
            END LOOP;
            EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I DEFAULT', parent, parent || '_default');
        END IF;

        RAISE WARNING '%: rebuilt % month partition(s) as whole months of the session time zone (%): %',
            parent, cardinality(wrong), current_setting('TimeZone'), array_to_string(wrong, ', ');
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING '%: correcting the month partitions failed (%) and was rolled back; they are as they were',
            parent, SQLERRM;
    END;
END
$repair$;
