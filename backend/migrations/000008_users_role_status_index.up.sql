-- 后台改角色/改状态需要在短事务里锁定全部 active admin 行（见 repo.UpdateRole /
-- repo.UpdateStatus），用行锁把并发管理操作串行化，避免两个事务各自基于旧快照
-- 同时放行、最终把 active admin 清零。
--
-- 没有这个索引时，SELECT ... WHERE role='admin' AND status='active' ... FOR UPDATE
-- 在 PG 会扫描 users 全表（锁住大量无关行），在 MySQL 还可能锁住整个扫描范围。
CREATE INDEX IF NOT EXISTS idx_users_role_status ON users(role, status);
