-- 会话吊销补偿表（outbox）：改角色/禁用用户先在业务事务内登记「该用户需要吊销
-- 全部会话与 access token」，提交后再尝试真正吊销；吊销失败时这一行就是持久化的
-- 待补偿任务，由后台补偿器重试，进程重启也不会丢。
--
-- 设计要点（ADR 0006 修订）：
-- - 主键 user_id：同一用户只保留「最新一次」吊销请求，重复登记而不是新增行；
-- - request_id：每次登记生成新的唯一 ID，是任务的**身份**。删除/记账必须带它：
--   version 会随「删除后重新登记」回到 1，多副本 worker 或即时吊销与后台补偿并行时，
--   仅靠 user_id+version 会把重建后的新请求误删；version 只保留用于排障；
-- - version：每次变更 +1（行存在期间单调），便于日志与排障，不承担身份校验；
-- - boundary_at：本次吊销的固定失效边界（登记时刻，毫秒精度）。只吊销「边界之前创建的
--   会话」，鉴权侧按同一毫秒边界判定会话新旧，因此补偿重试/多副本重复执行不会误踢
--   边界之后的新登录；
-- - next_attempt_at：失败后的下次执行时间。调度只取到期任务，避免最早的一批任务持续失败
--   时把批次名额占满，让后面的健康任务永远排不上；
-- - attempts / last_attempt_at / last_error 仅用于排障，不参与语义。
-- - 外键 ON DELETE CASCADE：用户被物理删除时待补偿任务一并消失，不需要残留孤儿行。
-- IF NOT EXISTS：升级回放脚本会 `force` 到旧版本后重放本迁移（force 只改版本号，
-- 不删对象），不幂等的 CREATE 会让「存量库重放」这条路直接失败。
CREATE TABLE IF NOT EXISTS pending_session_revocations (
    user_id         UUID PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    request_id      UUID NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    boundary_at     TIMESTAMPTZ NOT NULL,
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts        INTEGER NOT NULL DEFAULT 0,
    last_attempt_at TIMESTAMPTZ,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    last_error      TEXT
);

-- 补偿器只拉到期任务并按到期时间正序处理（WHERE next_attempt_at <= now ORDER BY ...）。
CREATE INDEX IF NOT EXISTS idx_pending_session_revocations_next_attempt
    ON pending_session_revocations (next_attempt_at);
