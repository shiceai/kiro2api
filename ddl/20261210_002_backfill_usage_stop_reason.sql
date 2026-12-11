-- 从详情里补上已有用量记录的结束原因（见上一个迁移）。
UPDATE usage_records SET stop_reason = json_extract(detail_json, '$.stop_reason')
WHERE json_valid(detail_json) AND json_type(detail_json, '$.stop_reason') = 'text';
