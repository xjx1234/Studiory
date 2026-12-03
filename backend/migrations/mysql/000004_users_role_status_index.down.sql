SET @has_users_role_status_index := (
    SELECT COUNT(*)
      FROM information_schema.statistics
     WHERE table_schema = DATABASE()
       AND table_name = 'users'
       AND index_name = 'idx_users_role_status'
);
SET @ddl := IF(@has_users_role_status_index > 0,
    'ALTER TABLE users DROP INDEX idx_users_role_status',
    'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
