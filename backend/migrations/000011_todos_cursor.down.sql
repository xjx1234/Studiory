CREATE INDEX IF NOT EXISTS idx_todos_user_created_at ON todos (user_id, created_at DESC);
DROP INDEX IF EXISTS idx_todos_cursor;
