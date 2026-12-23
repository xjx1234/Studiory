-- 原子替换 user_id 外键的支持索引；升级测试会从较早版本重复回放。
SET @ddl := IF(EXISTS (
    SELECT 1 FROM information_schema.statistics
    WHERE table_schema = DATABASE() AND table_name = 'todos' AND index_name = 'idx_todos_cursor'
), 'DO 0', 'ALTER TABLE todos ADD INDEX idx_todos_cursor (user_id, created_at DESC, id DESC), DROP INDEX idx_todos_user_created');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
