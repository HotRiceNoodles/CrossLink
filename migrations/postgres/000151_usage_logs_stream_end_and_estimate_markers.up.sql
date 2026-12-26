-- usage_logs：记下“这条流是怎么结束的”和“Token 数是不是网关估的”。
--
-- 流式应答被上游截断、应答头发出后一直不出字、流里带错误帧，或者客户端中途断开时，
-- 用量行和一条完整应答的行长得一模一样：都是 200，都带 Token 数。想数“有多少条流被
-- 截断”只能去翻网关日志。stream_end 记下结束方式：
--   * completed           —— 上游的终止标记到了（[DONE]、message_stop、终止事件）；
--   * interrupted         —— 没走到终止标记就结束了：上游截断、应答头发出后一直不出字
--                           直到超时、超过时长或大小上限、流里带错误帧；
--   * client_disconnected —— 客户端中途断开；
--   * guardrail_stopped   —— 被输出护栏终止（规则见 guardrail_rule）。
-- 非流式请求、没能进入流式的失败请求，和这一列出现之前的行是空串。
--
-- 上游没有报 Token 数时，网关按估算落账。此前从行上看不出哪些行是估出来的（账单、
-- 预算都按估算结算）。tokens_estimated 为真表示输入或输出至少有一边是估的。
--
-- usage_logs 是按月分区的表（迁移 000150）：对父表加列会递归到已有的分区。
-- 新装默认分区、老库还没转成分区表的，都适用。不建索引：这两列基数很低，按时间范围
-- 扫描时过滤它们就够了。

ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS stream_end      VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS tokens_estimated BOOLEAN     NOT NULL DEFAULT FALSE;
