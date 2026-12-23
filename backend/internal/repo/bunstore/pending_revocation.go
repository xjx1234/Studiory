package bunstore

import (
	"context"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// pendingRevocationRow 是 pending_session_revocations 的写入/读取模型。
// 该表在业务事务内登记、由补偿器读取与删除，没有对外契约。
type pendingRevocationRow struct {
	bun.BaseModel `bun:"table:pending_session_revocations,alias:pr"`

	UserID        uuid.UUID  `bun:"user_id,pk"`
	RequestID     uuid.UUID  `bun:"request_id"`
	Version       int64      `bun:"version"`
	BoundaryAt    time.Time  `bun:"boundary_at"`
	RequestedAt   time.Time  `bun:"requested_at"`
	Attempts      int        `bun:"attempts"`
	LastAttemptAt *time.Time `bun:"last_attempt_at"`
	NextAttemptAt time.Time  `bun:"next_attempt_at"`
	LastError     *string    `bun:"last_error"`
}

func (r *pendingRevocationRow) toRepo() *repo.PendingRevocation {
	out := &repo.PendingRevocation{
		UserID:        r.UserID,
		RequestID:     r.RequestID,
		Version:       r.Version,
		BoundaryAt:    r.BoundaryAt,
		RequestedAt:   r.RequestedAt,
		Attempts:      r.Attempts,
		LastAttemptAt: r.LastAttemptAt,
		NextAttemptAt: r.NextAttemptAt,
	}
	if r.LastError != nil {
		out.LastError = *r.LastError
	}
	return out
}

type pendingRevocationRepo struct {
	idb bun.IDB
	d   Dialect
}

// Upsert 登记一次吊销请求：已有行则换发 request_id、推进 version、重置重试状态并刷新边界。
// request_id 是任务身份：删除后重新登记会得到新的 ID（version 则回到 1），
// 因此旧任务的条件删除/记账不会命中新请求。方言差异见 Dialect。
func (r *pendingRevocationRepo) Upsert(ctx context.Context, userID uuid.UUID, boundary time.Time) (*repo.PendingRevocation, error) {
	// MySQL DATETIME 不带时区，DSN 按 UTC 读回；写入和查询参数也必须先转 UTC。
	boundary = boundary.UTC()
	row := &pendingRevocationRow{
		UserID:        userID,
		RequestID:     uuid.New(),
		Version:       1,
		BoundaryAt:    boundary,
		RequestedAt:   boundary,
		NextAttemptAt: boundary,
	}
	saved, err := r.d.upsertPendingRevocation(ctx, r.idb, row)
	if err != nil {
		return nil, err
	}
	return saved.toRepo(), nil
}

func (r *pendingRevocationRepo) List(ctx context.Context, due time.Time, limit int) ([]*repo.PendingRevocation, error) {
	rows := make([]pendingRevocationRow, 0)
	q := r.idb.NewSelect().
		Model(&rows).
		Where("next_attempt_at <= ?", due.UTC()).
		Order("next_attempt_at ASC", "requested_at ASC")
	if limit > 0 {
		q = q.Limit(int64(limit))
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}

	out := make([]*repo.PendingRevocation, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].toRepo())
	}
	return out, nil
}

// 在一条语句中统计，避免并发清理时两次 COUNT 观察到不同状态。空表两项都为 0。
func (r *pendingRevocationRepo) Counts(ctx context.Context, due time.Time) (total, dueCount int64, err error) {
	err = r.idb.NewSelect().
		Model((*pendingRevocationRow)(nil)).
		ColumnExpr("COUNT(*), COUNT(CASE WHEN next_attempt_at <= ? THEN 1 END)", due.UTC()).
		Scan(ctx, &total, &dueCount)
	return total, dueCount, err
}

// Delete 只删除「本次处理的任务」。request_id 不匹配说明用户又发生了新的权限变更，
// 那条更新的请求必须留给补偿器，不能被旧任务收尾时顺手删掉。
func (r *pendingRevocationRepo) Delete(ctx context.Context, userID, requestID uuid.UUID) error {
	_, err := r.idb.NewDelete().
		Model((*pendingRevocationRow)(nil)).
		Where("user_id = ?", userID).
		Where("request_id = ?", requestID).
		Exec(ctx)
	return err
}

// RecordAttempt 同样按任务身份记账：旧任务失败不能覆盖新任务的调度状态。
func (r *pendingRevocationRepo) RecordAttempt(ctx context.Context, userID, requestID uuid.UUID, cause string, at, nextAttemptAt time.Time) error {
	_, err := r.idb.NewUpdate().
		Model((*pendingRevocationRow)(nil)).
		Set("attempts = attempts + 1").
		Set("last_attempt_at = ?", at.UTC()).
		Set("next_attempt_at = ?", nextAttemptAt.UTC()).
		Set("last_error = ?", cause).
		Where("user_id = ?", userID).
		Where("request_id = ?", requestID).
		Exec(ctx)
	return err
}
