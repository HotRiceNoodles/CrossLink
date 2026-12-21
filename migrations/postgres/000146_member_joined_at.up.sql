-- 第 1 波次的小修：成员的加入时间。postgres 链尾 145 → 146，与 overlay 保留区间（106–110、126）无交集。
--
-- organization_members.joined_at 与 team_members.joined_at 大多是零值（0001 年）：模型上这个字段没有默认值，
-- GORM 按原样写入，列上的 DEFAULT NOW() 从没轮到过；启动回填与两条「添加成员」路径都没写它。
-- 新写入的行由模型的 BeforeCreate 补上（UTC），恢复一个被移除的成员时重新记。
-- 存量行何时加入已无从查起（成员表没有自己的创建时间），这里取账号的创建时间——一个已知的、不晚于实际加入时间的时刻：
-- 启动回填登记的默认组织成员接近它，后来手工加进组织 / 团队的则偏早。重跑无副作用。
-- organization_members.joined_at 是不带时区的 timestamp，应用按 UTC 读写它。存量行只有两种来历：「添加成员」与启动回填
-- 写的零值；建组织、SSO 建号时随手写的时间戳——写的是服务器本地时钟，服务器不在 UTC 上时控制台显示的加入时间
-- 晚了时区偏移（一次性实例上 +8 小时）。两种都按账号的创建时间回填，显式换到 UTC：后一种就在建号的同一个事务里，
-- 这个时间就是准的。
UPDATE organization_members AS om
   SET joined_at = u.created_at AT TIME ZONE 'UTC'
  FROM users AS u
 WHERE u.id = om.user_id;

-- 团队成员只有「添加成员」一条路径，存量行都是零值。
UPDATE team_members AS tm
   SET joined_at = u.created_at
  FROM users AS u
 WHERE u.id = tm.user_id
   AND tm.joined_at < '1000-01-01';
