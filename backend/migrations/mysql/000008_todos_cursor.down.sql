ALTER TABLE todos ADD INDEX idx_todos_user_created (user_id, created_at DESC), DROP INDEX idx_todos_cursor;
