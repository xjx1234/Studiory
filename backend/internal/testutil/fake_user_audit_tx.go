package testutil

import (
	"context"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// FakeUserAuditTx 是 repo.UserAuditTxRunner 的内存实现：用预设的 Users/Audit/Pending
// 执行闭包，可注入开启事务的错误，并记录调用次数。Users 为 *FakeUserRepo 时
// 会模拟回滚：闭包返回错误则还原执行前的用户快照（审计无回滚语义，失败即未写入）；
// Pending 为 *FakePendingRevocationRepo 时同样还原登记行（补偿任务与变更同生共死）。
type FakeUserAuditTx struct {
	Users   repo.UserRepo
	Audit   repo.AdminAuditRepo
	Pending repo.PendingRevocationRepo

	Calls    int
	BeginErr error
}

func (f *FakeUserAuditTx) WithUserAuditTx(_ context.Context, fn func(repo.UserRepo, repo.AdminAuditRepo, repo.PendingRevocationRepo) error) error {
	f.Calls++
	if f.BeginErr != nil {
		return f.BeginErr
	}

	if f.Pending == nil {
		f.Pending = NewFakePendingRevocationRepo()
	}

	fakeUsers, ok := f.Users.(*FakeUserRepo)
	var snapshot map[uuid.UUID]*repo.User
	if ok {
		snapshot = make(map[uuid.UUID]*repo.User, len(fakeUsers.Users))
		for id, u := range fakeUsers.Users {
			cp := *u
			snapshot[id] = &cp
		}
	}

	fakePending, pendingOK := f.Pending.(*FakePendingRevocationRepo)
	var pendingSnapshot map[uuid.UUID]*repo.PendingRevocation
	if pendingOK {
		pendingSnapshot = fakePending.snapshot()
	}

	err := fn(f.Users, f.Audit, f.Pending)
	if err != nil {
		if ok {
			fakeUsers.Users = snapshot
		}
		if pendingOK {
			fakePending.restore(pendingSnapshot)
		}
	}
	return err
}

// WithUserRevocationTx 复用同一套快照回滚逻辑，不写审计。
func (f *FakeUserAuditTx) WithUserRevocationTx(ctx context.Context, fn func(repo.UserRepo, repo.PendingRevocationRepo) error) error {
	return f.WithUserAuditTx(ctx, func(users repo.UserRepo, _ repo.AdminAuditRepo, pending repo.PendingRevocationRepo) error {
		return fn(users, pending)
	})
}
