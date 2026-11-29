-- 0057: 每道题可以单独设置程序输出的最大长度（KB）。
-- 默认 1024KB 与旧行为一致；上限 16MB 由 API 与判机共同守住。
ALTER TABLE problems ADD COLUMN output_limit_kb INTEGER NOT NULL DEFAULT 1024;