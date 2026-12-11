//go:build integration

package conformance

import (
	"context"
	"errors"
	"testing"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// RunUserAuditTx 执行「用户变更 + 审计」同事务用例（ADR 0003）；ColumnText 必填。
func RunUserAuditTx(t *testing.T, env Env) {
	t.Helper()
	requireBase(t, env)
	if env.ColumnText == nil {
		t.Fatal("conformance: ColumnText is nil (required by UserAuditTx cases)")
	}
	runCases(t, env, []suiteCase{
		{"UserAuditTxCommit", testUserAuditTxCommit},
		{"UserAuditTxAuditFailureRollsBack", testUserAuditTxAuditFailureRollsBack},
	})
}

func testUserAuditTxCommit(t *testing.T, env Env) {
	ctx := context.Background()
	operator := createUser(t, env, repo.RoleAdmin)
	target := createUser(t, env, repo.RoleUser)

	err := env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo) error {
		change, err := users.UpdateRole(ctx, target.ID, repo.RoleAdmin)
		if err != nil {
			return err
		}
		return audit.Create(ctx, &repo.AdminAuditLog{
			OperatorID: &operator.ID,
			TargetID:   &target.ID,
			Action:     "user.role.update",
			Before:     map[string]string{"role": change.Before.Role},
			After:      map[string]string{"role": change.After.Role},
		})
	})
	if err != nil {
		t.Fatalf("WithUserAuditTx: %v", err)
	}

	got, err := env.Storage.Users().GetByID(ctx, target.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Role != repo.RoleAdmin {
		t.Errorf("role after commit = %q, want admin", got.Role)
	}

	rows := readAuditRows(t, env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	row := mustAuditRow(t, rows, "user.role.update")
	assertAuditIDs(t, row, operator.ID, target.ID)
	if !row.before.Valid || row.before.String != `{"role": "user"}` {
		t.Errorf("audit before = %#v, want %q", row.before, `{"role": "user"}`)
	}
	if !row.after.Valid || row.after.String != `{"role": "admin"}` {
		t.Errorf("audit after = %#v, want %q", row.after, `{"role": "admin"}`)
	}
}

// testUserAuditTxAuditFailureRollsBack 用不存在的 operator_id 触发外键失败
// （PG 23503 / MySQL 1452），迫使审计写入在事务内失败：业务变更必须整体回滚，
// 错误不得被映射成 repo 哨兵（仓储层只映射 no-rows 与唯一冲突）。
func testUserAuditTxAuditFailureRollsBack(t *testing.T, env Env) {
	ctx := context.Background()
	createUser(t, env, repo.RoleAdmin)
	target := createUser(t, env, repo.RoleUser)

	missing := uuid.New()
	err := env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo) error {
		if _, err := users.UpdateStatus(ctx, target.ID, repo.StatusDisabled); err != nil {
			return err
		}
		return audit.Create(ctx, &repo.AdminAuditLog{
			OperatorID: &missing,
			TargetID:   &target.ID,
			Action:     "user.status.update",
			Before:     map[string]string{"status": repo.StatusActive},
			After:      map[string]string{"status": repo.StatusDisabled},
		})
	})
	if err == nil {
		t.Fatal("WithUserAuditTx = nil, want audit FK violation error")
	}
	if errors.Is(err, repo.ErrNotFound) || errors.Is(err, repo.ErrAlreadyExists) {
		t.Fatalf("error = %v, FK violation must not be mapped to a repo sentinel", err)
	}

	got, err := env.Storage.Users().GetByID(ctx, target.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Status != repo.StatusActive {
		t.Fatalf("status after rollback = %q, want active", got.Status)
	}
	if rows := readAuditRows(t, env); len(rows) != 0 {
		t.Fatalf("audit rows after rollback = %d, want 0", len(rows))
	}
}
