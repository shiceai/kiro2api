-- 已清理的用量记录的合计：清理超过保留期的记录时，在同一个事务里先把要删的这批累加进来再删（见
-- store.PurgeUsageBatch），概览的"总"统计 = 这里 + 还在的记录，不受保留天数影响。只有一行（id = 1），
-- 没清理过时没有这一行。successes 是 2xx 的条数；unpriced 是有 Token 却没算出费用的条数；
-- first_at 是归档进来的记录里最早一条的时间（Unix 毫秒）。
CREATE TABLE IF NOT EXISTS usage_archive (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    requests      INTEGER NOT NULL DEFAULT 0,
    successes     INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cached_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens  INTEGER NOT NULL DEFAULT 0,
    cost_nanos    INTEGER NOT NULL DEFAULT 0,
    unpriced      INTEGER NOT NULL DEFAULT 0,
    first_at      INTEGER NOT NULL DEFAULT 0
) STRICT;
