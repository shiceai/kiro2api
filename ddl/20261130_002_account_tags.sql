-- 账号标签：只用来在账号页筛选、批量勾选和备注，不影响调度。一个账号可以有多个标签，同一账号的标签不分大小写
-- 不重复（tag 的 COLLATE NOCASE 让主键按不分大小写比较），按添加先后排（rowid），删账号时连带删。
CREATE TABLE IF NOT EXISTS account_tags (
    account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    tag        TEXT    NOT NULL COLLATE NOCASE,
    PRIMARY KEY (account_id, tag)
) STRICT;
