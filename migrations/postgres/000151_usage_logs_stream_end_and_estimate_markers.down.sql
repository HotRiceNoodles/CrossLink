-- 回退 000151：去掉 stream_end 与 tokens_estimated 两列。
-- 回退后这两个标记记录的数据丢失（回退前写入的行不再能区分中断与完整、估算与上游数字）。
-- 回退到旧二进制是安全的：旧版本不认识这两列，写入时取默认值。
ALTER TABLE usage_logs
    DROP COLUMN IF EXISTS stream_end;
ALTER TABLE usage_logs
    DROP COLUMN IF EXISTS tokens_estimated;
