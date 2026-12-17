//go:build integration

package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// RunUserRevocationTx 在两个引擎验证密码与任务提交/回滚的原子性。
func RunUserRevocationTx(t *testing.T, env Env) {
	t.Helper()
	requireBase(t, env)
	runCases(t, env, []suiteCase{
		{"PasswordRevocationCommit", testPasswordRevocationCommit},
		{"PasswordRevocationOutboxFailureRollsBack", testPasswordRevocationOutboxFailureRollsBack},
		{"PasswordRevocationCallbackFailureRollsBack", testPasswordRevocationCallbackFailureRollsBack},
	})
}

func testPasswordRevocationCommit(t *testing.T, env Env) {
	ctx := context.Background()
	user := createUser(t, env, repo.RoleUser)
	err := env.Storage.WithUserRevocationTx(ctx, func(users repo.UserRepo, pending repo.PendingRevocationRepo) error {
		if _, err := users.UpdatePassword(ctx, user.ID, "new hash"); err != nil {
			return err
		}
		_, err := pending.Upsert(ctx, user.ID, time.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := env.Storage.Users().GetByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PasswordHash == nil || *got.PasswordHash != "new hash" {
		t.Fatal("password not committed")
	}
	rows := mustListPending(t, env)
	if len(rows) != 1 || rows[0].UserID != user.ID {
		t.Fatalf("tasks=%+v", rows)
	}
}

func testPasswordRevocationOutboxFailureRollsBack(t *testing.T, env Env) {
	testPasswordRevocationRollback(t, env, true)
}
func testPasswordRevocationCallbackFailureRollsBack(t *testing.T, env Env) {
	testPasswordRevocationRollback(t, env, false)
}
func testPasswordRevocationRollback(t *testing.T, env Env, failInsert bool) {
	t.Helper()
	ctx := context.Background()
	user := createUser(t, env, repo.RoleUser)
	err := env.Storage.WithUserRevocationTx(ctx, func(users repo.UserRepo, pending repo.PendingRevocationRepo) error {
		if _, err := users.UpdatePassword(ctx, user.ID, "must roll back"); err != nil {
			return err
		}
		target := user.ID
		if failInsert {
			target = uuid.New()
		} // 真实外键失败，密码写入必须一起回滚。
		if _, err := pending.Upsert(ctx, target, time.Now()); err != nil {
			return err
		}
		return errors.New("abort after both writes")
	})
	if err == nil {
		t.Fatal("expected transaction failure")
	}
	got, err := env.Storage.Users().GetByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if (got.PasswordHash == nil) != (user.PasswordHash == nil) || (got.PasswordHash != nil && *got.PasswordHash != *user.PasswordHash) {
		t.Fatal("password escaped rollback")
	}
	if rows := mustListPending(t, env); len(rows) != 0 {
		t.Fatalf("task escaped rollback: %+v", rows)
	}
}
