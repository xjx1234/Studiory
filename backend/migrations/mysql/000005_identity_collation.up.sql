-- 000005：把大小写敏感的标识列从表默认的 utf8mb4_unicode_ci 改成 utf8mb4_bin，
-- 与 PG 的 text 比较语义对齐。
--
-- 保留 email 的 ci：PG 000005 用 lower(email) 表达式唯一索引表达「邮箱不区分大小写」，
-- MySQL 侧继续依赖 email 列的 ci 排序规则，两者等价。
--
-- role/status 只允许固定的小写枚举值；provider 由服务层统一转小写。若存量数据里
-- 出现 'ADMIN'/'ACTIVE'/'WeChat' 等大小写变体（旧 CHECK/ci 唯一键允许），迁移必须
-- 中止而不是静默转小写——转小写可能把一个实际未被代码当作管理员的行变成管理员，
-- 或改变 OAuth 身份的唯一键语义。预检失败时版本表停在 dirty，处理方式见 docs/deploy.md。
--
-- password_hash、open_id、provider 改为 bin 后，等值比较、唯一键与 JOIN 都区分
-- 大小写；这是 OAuth 身份与 CAS 改密的正确语义，也与 PG 一致。
--
-- 约束的 DROP/ADD 按 information_schema 判重：MySQL 没有 DROP CHECK IF EXISTS，
-- 而多语句迁移不是事务性的；若上次在 drop 约束后中断，重跑必须能跳过已缺失的
-- 约束并继续完成剩余步骤，而不是再次失败。

DROP PROCEDURE IF EXISTS tmp_assert_identity_enum_lowercase;
CREATE PROCEDURE tmp_assert_identity_enum_lowercase()
BEGIN
    DECLARE enum_conflicts TEXT DEFAULT NULL;
    DECLARE provider_conflicts TEXT DEFAULT NULL;
    DECLARE msg TEXT DEFAULT NULL;

    SELECT GROUP_CONCAT(CONCAT(id, ' role=', role, ' status=', status) ORDER BY id SEPARATOR '; ')
      INTO enum_conflicts
      FROM users
     WHERE BINARY role NOT IN ('admin', 'user')
        OR BINARY status NOT IN ('active', 'disabled');

    IF enum_conflicts IS NOT NULL THEN
        SET msg = LEFT(CONCAT('migration 000005 aborted: role/status must be lowercase -> ', enum_conflicts), 128);
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = msg;
    END IF;

    SELECT GROUP_CONCAT(CONCAT(id, ' provider=', provider) ORDER BY id SEPARATOR '; ')
      INTO provider_conflicts
      FROM user_oauth
     WHERE BINARY provider <> BINARY LOWER(provider);

    IF provider_conflicts IS NOT NULL THEN
        SET msg = LEFT(CONCAT('migration 000005 aborted: provider must be lowercase -> ', provider_conflicts), 128);
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = msg;
    END IF;
END;
CALL tmp_assert_identity_enum_lowercase();
DROP PROCEDURE tmp_assert_identity_enum_lowercase;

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
    MODIFY COLUMN password_hash VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NULL,
    MODIFY COLUMN role VARCHAR(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'user',
    MODIFY COLUMN status VARCHAR(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'active';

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
    MODIFY COLUMN provider VARCHAR(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
    MODIFY COLUMN open_id VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL;
