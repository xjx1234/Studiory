-- 后台改角色/改状态需要在短事务里锁定全部 active admin 行（见 repo.UpdateRole /
-- repo.UpdateStatus），用行锁把并发管理操作串行化，避免两个事务各自基于旧快照
-- 同时放行、最终把 active admin 清零。
--
-- 没有这个索引时，SELECT ... WHERE role='admin' AND status='active' ... FOR UPDATE
-- 会扫描 users 全表，在 InnoDB 下可能锁住大量无关行。
--
-- MySQL 不支持 CREATE INDEX IF NOT EXISTS；用 information_schema 判重，保证
-- migration_upgrade 的 force -> up 重放路径不会因索引已存在而失败。
SET @has_users_role_status_index := (
    SELECT COUNT(*)
      FROM information_schema.statistics
     WHERE table_schema = DATABASE()
       AND table_name = 'users'
       AND index_name = 'idx_users_role_status'
);
SET @ddl := IF(@has_users_role_status_index = 0,
    'ALTER TABLE users ADD INDEX idx_users_role_status (role, status)',
    'DO 0');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
