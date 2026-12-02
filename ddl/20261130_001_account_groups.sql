-- 账号分组：API Key 可以限定只用某些分组的账号，没限定的 Key 用全部账号。
-- 一个账号最多属于一个分组（accounts.group_id，NULL 是未分组），删分组时它的账号变成未分组。
-- api_key_groups 是 Key 限定的分组，删 Key 时连带删；group_id 的外键不带 ON DELETE：还有 Key 限定着的分组
-- 不能删（管理接口先检查并说明是哪些 Key），否则只限定了这个分组的 Key 会悄悄变成能用全部账号。
CREATE TABLE IF NOT EXISTS account_groups (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_groups_name ON account_groups (name COLLATE NOCASE);

ALTER TABLE accounts ADD COLUMN group_id INTEGER REFERENCES account_groups(id) ON DELETE SET NULL;

CREATE TABLE IF NOT EXISTS api_key_groups (
    api_key_id INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    group_id   INTEGER NOT NULL REFERENCES account_groups(id),
    PRIMARY KEY (api_key_id, group_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_api_key_groups_group ON api_key_groups (group_id);
