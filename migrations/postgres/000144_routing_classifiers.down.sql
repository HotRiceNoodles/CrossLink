-- 撤销 000144：三张表、账本上的两列与两个动作位去掉。已标注的样本与评测报告随表删除。
ALTER TABLE usage_logs DROP COLUMN IF EXISTS classifier_detail;
ALTER TABLE usage_logs DROP COLUMN IF EXISTS classifier_id;

DROP TABLE IF EXISTS routing_classifier_evals;
DROP TABLE IF EXISTS routing_classifier_samples;
DROP TABLE IF EXISTS routing_classifiers;

DELETE FROM role_permissions WHERE action IN ('routing_classifier:list', 'routing_classifier:manage');

-- 规则里残留的 label 条件在引擎里恒不成立（没有分类器了），留在原处不会让请求出错；
-- 删掉它们会改写客户手写的规则，所以不动。
