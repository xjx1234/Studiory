-- MySQL 8.4，索引存在时允许重复回放。
SET @ddl := IF(EXISTS (
    SELECT 1 FROM information_schema.statistics
    WHERE table_schema = DATABASE() AND table_name = 'users' AND index_name = 'idx_users_cursor'
), 'DO 0', 'ALTER TABLE users ADD INDEX idx_users_cursor (created_at DESC, id DESC)');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
