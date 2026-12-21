-- 第 2 波次的小修：清理多余的 default 组织成员行。postgres 链尾 146 → 147，与 overlay 保留区间（106–110、126）无交集。
--
-- 历史启动回填与新账号默认归属会把账号写入 default 组织；当账号随后已加入其他在用（deleted_at IS NULL）组织时，
-- default 组织里残留的有效成员行会让组织切换器多出「默认组织」，也会把无关账号算进默认组织成员列表。
-- 这里仅软删除（deleted_at = UTC NOW()）那些已经在别的在用组织里拥有有效成员行的 default 组织有效成员行：
-- 仅属于 default、或在别的组织里已被移除 / 该组织已被软删的账号，其 default 成员行原样保留；重跑无副作用。
UPDATE organization_members AS om
   SET deleted_at = NOW() AT TIME ZONE 'UTC'
  FROM organizations AS d
 WHERE d.id = om.org_id
   AND d.name = 'default'
   AND d.deleted_at IS NULL
   AND om.deleted_at IS NULL
   AND EXISTS (
       SELECT 1
         FROM organization_members AS other
         JOIN organizations AS o ON o.id = other.org_id
        WHERE other.user_id = om.user_id
          AND other.org_id <> om.org_id
          AND other.deleted_at IS NULL
          AND o.deleted_at IS NULL
   );
