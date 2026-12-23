package testutil

import (
	"context"
	"sort"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// FakePendingRevocationRepo 是 repo.PendingRevocationRepo 的内存实现。
//
// 语义与真实仓储保持一致：Upsert 换发 request_id 并推进版本（同一用户始终一行）、
// List 只返回到期任务、Delete / RecordAttempt 带 request_id 条件（不匹配即静默丢弃）。
type FakePendingRevocationRepo struct {
	Rows map[uuid.UUID]*repo.PendingRevocation

	// Err 让所有方法统一失败，用于模拟仓储整体不可用。
	Err error
	// FailRecordAttempt 只让记账失败，用于验证调用方不会因此认为补偿成功。
	FailRecordAttempt error
	// FailDelete 只让删除失败，用于模拟「吊销成功、outbox 清理失败」。
	FailDelete error
	// OnDelete 在删除前执行，可在其中注入「并发发生了新的权限变更」。
	OnDelete func(userID, requestID uuid.UUID)

	Upserts  int
	Deletes  int
	Attempts int
}

func NewFakePendingRevocationRepo() *FakePendingRevocationRepo {
	return &FakePendingRevocationRepo{Rows: make(map[uuid.UUID]*repo.PendingRevocation)}
}

func (f *FakePendingRevocationRepo) Upsert(_ context.Context, userID uuid.UUID, boundary time.Time) (*repo.PendingRevocation, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	f.Upserts++
	if f.Rows == nil {
		f.Rows = make(map[uuid.UUID]*repo.PendingRevocation)
	}

	row, ok := f.Rows[userID]
	if !ok {
		row = &repo.PendingRevocation{UserID: userID}
		f.Rows[userID] = row
	}
	row.RequestID = uuid.New()
	row.Version++
	row.BoundaryAt = boundary
	row.RequestedAt = boundary
	row.Attempts = 0
	row.LastAttemptAt = nil
	row.NextAttemptAt = boundary
	row.LastError = ""

	cp := *row
	return &cp, nil
}

func (f *FakePendingRevocationRepo) List(_ context.Context, due time.Time, limit int) ([]*repo.PendingRevocation, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	out := make([]*repo.PendingRevocation, 0, len(f.Rows))
	for _, row := range f.Rows {
		if row.NextAttemptAt.After(due) {
			continue // 未到期：与真实 SQL 的 WHERE next_attempt_at <= ? 一致
		}
		cp := *row
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].NextAttemptAt.Equal(out[j].NextAttemptAt) {
			return out[i].NextAttemptAt.Before(out[j].NextAttemptAt)
		}
		return out[i].RequestedAt.Before(out[j].RequestedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *FakePendingRevocationRepo) Counts(_ context.Context, due time.Time) (total, dueCount int64, err error) {
	if f.Err != nil {
		return 0, 0, f.Err
	}
	for _, row := range f.Rows {
		if !row.NextAttemptAt.After(due) {
			dueCount++
		}
	}
	return int64(len(f.Rows)), dueCount, nil
}

func (f *FakePendingRevocationRepo) Delete(_ context.Context, userID, requestID uuid.UUID) error {
	if f.OnDelete != nil {
		f.OnDelete(userID, requestID)
	}
	if f.FailDelete != nil {
		return f.FailDelete
	}
	if f.Err != nil {
		return f.Err
	}
	f.Deletes++

	row, ok := f.Rows[userID]
	if !ok || row.RequestID != requestID {
		// 任务身份不匹配：已有更新的请求，旧结果必须丢弃（与 SQL 的条件删除一致）。
		return nil
	}
	delete(f.Rows, userID)
	return nil
}

func (f *FakePendingRevocationRepo) RecordAttempt(_ context.Context, userID, requestID uuid.UUID, cause string, at, nextAttemptAt time.Time) error {
	if f.FailRecordAttempt != nil {
		return f.FailRecordAttempt
	}
	if f.Err != nil {
		return f.Err
	}
	f.Attempts++

	row, ok := f.Rows[userID]
	if !ok || row.RequestID != requestID {
		return nil
	}
	row.Attempts++
	row.LastAttemptAt = &at
	row.NextAttemptAt = nextAttemptAt
	row.LastError = cause
	return nil
}

// snapshot/restore 供 FakeUserAuditTx 模拟回滚。
func (f *FakePendingRevocationRepo) snapshot() map[uuid.UUID]*repo.PendingRevocation {
	if f == nil {
		return nil
	}
	out := make(map[uuid.UUID]*repo.PendingRevocation, len(f.Rows))
	for id, row := range f.Rows {
		cp := *row
		out[id] = &cp
	}
	return out
}

func (f *FakePendingRevocationRepo) restore(snapshot map[uuid.UUID]*repo.PendingRevocation) {
	if f == nil {
		return
	}
	f.Rows = snapshot
}
