package testutil

import (
	"context"
	"errors"

	"backend/internal/repo"
)

// FakeAuditRepo 是 repo.AdminAuditRepo 的内存实现。
// 通过 Logs 断言写入了哪些审计记录；Err 非 nil 时所有写入都失败；
// TransientErr 只在 Failures 指定的前 N 次写入中返回（模拟可重试故障）。
type FakeAuditRepo struct {
	Logs         []*repo.AdminAuditLog
	Err          error
	TransientErr error
	Failures     int
}

func (r *FakeAuditRepo) Create(_ context.Context, entry *repo.AdminAuditLog) error {
	if r.Failures > 0 {
		r.Failures--
		if r.TransientErr != nil {
			return r.TransientErr
		}
		return errors.New("transient audit failure")
	}
	if r.Err != nil {
		return r.Err
	}
	r.Logs = append(r.Logs, entry)
	return nil
}
