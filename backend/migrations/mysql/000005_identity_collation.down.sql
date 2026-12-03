-- 回滚到 000004 的 ci 排序规则。
-- 注意：如果 000005 之后写入过仅大小写不同的 open_id/provider，或大小写变体的
-- role/status，本回滚可能因唯一键/CHECK 冲突而失败；这是有意的 loud failure，
-- 不要通过删除数据来强行回滚。
--
-- 与 up 一样按 information_schema 判重：MySQL 没有 DROP CHECK IF EXISTS，
-- 回滚在 drop 之后中断时，重跑必须能继续完成。
SET @has_chk_users_role := (
    SELECT COUNT(*)
      FROM information_schema.table_constraints
     WHERE table_schema = DATABASE()
       AND table_name = 'users'
       AND constraint_name = 'chk_users_role'
       AND constraint_type = 'CHECK'
);
SET @ddl := IF(@has_chk_users_role > 0,
    'ALTER TABLE users DROP CHECK chk_users_role',
    'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @has_chk_users_status := (
    SELECT COUNT(*)
      FROM information_schema.table_constraints
     WHERE table_schema = DATABASE()
       AND table_name = 'users'
       AND constraint_name = 'chk_users_status'
       AND constraint_type = 'CHECK'
);
SET @ddl := IF(@has_chk_users_status > 0,
    'ALTER TABLE users DROP CHECK chk_users_status',
    'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

ALTER TABLE users
    MODIFY COLUMN password_hash VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NULL,
    MODIFY COLUMN role VARCHAR(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'user',
    MODIFY COLUMN status VARCHAR(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'active';

SET @has_chk_users_role := (
    SELECT COUNT(*)
      FROM information_schema.table_constraints
     WHERE table_schema = DATABASE()
       AND table_name = 'users'
       AND constraint_name = 'chk_users_role'
       AND constraint_type = 'CHECK'
);
SET @ddl := IF(@has_chk_users_role = 0,
    'ALTER TABLE users ADD CONSTRAINT chk_users_role CHECK (role IN (''admin'', ''user''))',
    'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @has_chk_users_status := (
    SELECT COUNT(*)
      FROM information_schema.table_constraints
     WHERE table_schema = DATABASE()
       AND table_name = 'users'
       AND constraint_name = 'chk_users_status'
       AND constraint_type = 'CHECK'
);
SET @ddl := IF(@has_chk_users_status = 0,
    'ALTER TABLE users ADD CONSTRAINT chk_users_status CHECK (status IN (''active'', ''disabled''))',
    'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

ALTER TABLE user_oauth
    MODIFY COLUMN provider VARCHAR(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
    MODIFY COLUMN open_id VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL;
