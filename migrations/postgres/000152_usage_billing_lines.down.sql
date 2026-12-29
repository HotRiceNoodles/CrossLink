-- 回退 000152：去掉用量计费明细表。
-- 回退后已写入的分量明细丢失（usage_logs 上的成本总额与 Token 数不受影响，账单总额不变）。
-- 回退到旧二进制是安全的：旧版本不认识这张表，照常只写 usage_logs。
DROP TABLE IF EXISTS usage_billing_lines;
