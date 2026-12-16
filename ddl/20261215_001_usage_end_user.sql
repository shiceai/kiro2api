-- 用量记录的下游用户：前面还有一层网关（如 new-api）、多人共用一个 Key 时，那层网关在 X-End-User 请求头里带上
-- 它自己的用户标识。单独成列，用量页按它筛选；拒答保护也按它区分调用方。没带时为空。
ALTER TABLE usage_records ADD COLUMN end_user TEXT NOT NULL DEFAULT '';
