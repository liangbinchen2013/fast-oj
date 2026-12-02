-- 0058: 动态限流与 IP 标记。
--
-- 四个配额（每秒 / 每分钟 / 每小时 / 每天）是站点设置，存在 site_settings 里，
-- 随 /admin/ips 的限流表单一起改，所以这张表只记"谁被标记了、为什么、到什么时候"。
--
-- 标记要跨重启存活：配额的计数（窗口）在内存里，重启归零可以接受，但一个已经
-- 被标记的地址不能靠重启洗掉。bucket 记触发它的桶（1s / 1min / 1h / 1day），
-- 解除时间在 API 层按桶换算（1s→10 分钟，1min→1 小时，1h→1 天，1day→3 天），
-- 存 until 是为了让读取方不必再算一遍。
--
-- created_by 为 NULL 表示系统自动标记；管理员手动标记时记下是谁。note 只给管理员看。

CREATE TABLE ip_marks (
    ip         TEXT    PRIMARY KEY,
    bucket     TEXT    NOT NULL,
    marked_at  INTEGER NOT NULL,
    until      INTEGER NOT NULL,
    note       TEXT    NOT NULL DEFAULT '',
    created_by INTEGER REFERENCES users(id) ON DELETE SET NULL
);

-- 到期清理按 until 扫，列表按 marked_at 排；数据量很小，一条索引够用。
CREATE INDEX ip_marks_until ON ip_marks(until);
