package repo

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// PendingRevocation 是一条待补偿的「吊销某用户全部会话与 access token」任务。
//
// 由管理操作在业务事务内登记（与角色/状态变更同生共死），提交后若 Redis 吊销失败，
// 这一行就留在库里等待后台补偿器重试；进程重启不会丢。
//
// 三个字段决定语义，其余只用于排障：
//   - RequestID：任务身份。每次登记换新，删除/失败记账必须带它。version 会随
//     「删除后重新登记」回到 1，多副本 worker 或即时吊销与后台补偿并行时，
//     仅靠 user_id+version 会把重建后的新请求误删/误改；
//   - BoundaryAt：本次吊销的固定失效边界（登记时刻）。只吊销边界之前创建的会话与
//     边界之前签发的 access token，因此重试与多副本重复执行不会误踢边界之后的新登录；
//   - NextAttemptAt：到期时间。补偿器只取到期任务，失败任务被推迟后不再占用批次名额。
type PendingRevocation struct {
	UserID        uuid.UUID
	RequestID     uuid.UUID
	Version       int64
	BoundaryAt    time.Time
	RequestedAt   time.Time
	Attempts      int
	LastAttemptAt *time.Time
	NextAttemptAt time.Time
	LastError     string
}

// PendingRevocationRepo 持久化待补偿的会话吊销任务（outbox 语义）。
//
// 关键约束：
//   - Upsert 是「推进版本 + 换发 request_id」而不是插入新行：同一用户始终只有一行，
//     返回落库后的任务，调用方必须用返回的 RequestID 做后续的 Delete / RecordAttempt；
//   - Upsert 会出现在 WithUserAuditTx 的事务闭包里，必须能安全地重复执行
//     （MySQL 方言对 1213 会整事务重试）；
//   - Delete / RecordAttempt 带 RequestID 条件：不匹配说明已有更新的请求，
//     本次结果必须丢弃（不删、不改），由补偿器处理新任务；
//   - List 只返回到期任务（next_attempt_at <= now），按到期时间正序。
type PendingRevocationRepo interface {
	Upsert(ctx context.Context, userID uuid.UUID, boundary time.Time) (*PendingRevocation, error)
	List(ctx context.Context, due time.Time, limit int) ([]*PendingRevocation, error)
	// Counts 在同一快照统计总积压（含退避）和到期数，不受 List 的批量上限影响。
	Counts(ctx context.Context, due time.Time) (total, dueCount int64, err error)
	Delete(ctx context.Context, userID, requestID uuid.UUID) error
	RecordAttempt(ctx context.Context, userID, requestID uuid.UUID, cause string, at, nextAttemptAt time.Time) error
}
