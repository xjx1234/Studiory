-- 会话吊销补偿表（outbox），与 PG 侧 000009 对齐。
-- 改角色/禁用用户在业务事务内登记待吊销用户，提交后尝试真正吊销；
-- 吊销失败时该行由后台补偿器重试，进程重启不丢。
--
-- 主键 user_id 让同一用户只保留最新一次请求；request_id 每次登记都换新，
-- 删除/记账必须带 request_id（任务身份）。只靠 version 不够：删除后重新登记 version
-- 会回到 1，旧任务收尾会误删新请求。version 仅用于排障。
-- boundary_at 是本次吊销的固定失效边界；next_attempt_at 用于失败后的到期调度。
CREATE TABLE IF NOT EXISTS pending_session_revocations (
    user_id         CHAR(36) NOT NULL,
    request_id      CHAR(36) NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    boundary_at     DATETIME(6) NOT NULL,
    requested_at    DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    attempts        INT NOT NULL DEFAULT 0,
    last_attempt_at DATETIME(6) NULL,
    next_attempt_at DATETIME(6) NOT NULL,
    last_error      TEXT NULL,
    PRIMARY KEY (user_id),
    INDEX idx_pending_session_revocations_next_attempt (next_attempt_at),
    CONSTRAINT fk_pending_revocations_user FOREIGN KEY (user_id) REFERENCES users (id)
        ON UPDATE NO ACTION ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
