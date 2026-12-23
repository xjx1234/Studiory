-- 支持后台用户列表按 (created_at, id) 严格倒序续读。
CREATE INDEX IF NOT EXISTS idx_users_cursor ON users (created_at DESC, id DESC);
