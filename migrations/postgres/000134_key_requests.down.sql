-- key_request 的两个动作是 000134 才有的：表没了它们就没有意义，所有角色手里的一并收回。
DELETE FROM role_permissions WHERE action IN ('key_request:create', 'key_request:review');

DROP TABLE IF EXISTS key_requests;
