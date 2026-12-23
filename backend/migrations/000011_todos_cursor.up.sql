-- 新索引也覆盖旧索引的前缀，先建后删。
CREATE INDEX IF NOT EXISTS idx_todos_cursor ON todos (user_id, created_at DESC, id DESC);
DROP INDEX IF EXISTS idx_todos_user_created_at;
