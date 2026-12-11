package testutil

import (
	"context"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// FakeUserAuditTx 是 repo.UserAuditTxRunner 的内存实现：用预设的 Users/Audit
// 执行闭包，可注入开启事务的错误，并记录调用次数。Users 为 *FakeUserRepo 时
// 会模拟回滚：闭包返回错误则还原执行前的用户快照（审计无回滚语义，失败即未写入）。
type FakeUserAuditTx struct {
	Users repo.UserRepo
	Audit repo.AdminAuditRepo

	Calls    int
	BeginErr error
}

func (f *FakeUserAuditTx) WithUserAuditTx(_ context.Context, fn func(repo.UserRepo, repo.AdminAuditRepo) error) error {
	f.Calls++
	if f.BeginErr != nil {
		return f.BeginErr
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

	err := fn(f.Users, f.Audit)
	if err != nil && ok {
		fakeUsers.Users = snapshot
	}
	return err
}
