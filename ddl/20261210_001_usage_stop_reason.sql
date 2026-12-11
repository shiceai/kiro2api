-- 用量记录的结束原因（回给客户端的 stop_reason，和 detail_json 里的 stop_reason 相同）单独成列：用量页按它统计、
-- 筛选拒答，不用逐条解析详情。上游没完整返回（失败、中途断开）时为空。
ALTER TABLE usage_records ADD COLUMN stop_reason TEXT NOT NULL DEFAULT '';
