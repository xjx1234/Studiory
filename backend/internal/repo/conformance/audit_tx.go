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
		{"UserAuditTxCrossAdminConcurrent", testUserAuditTxCrossAdminConcurrent},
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

// testUserAuditTxCrossAdminConcurrent 是 ADR 0003 决策 6 的并发冒烟：
// 两名 active admin 各持对方为目标，多轮并发走 WithUserAuditTx（更新 + 审计 INSERT）。
// 锁序正确时每轮恰好 1 成功 + 1 ErrLastAdmin；任何其他错误（PG 40P01 / MySQL 1213
// 重试耗尽）都直接失败——PG 无重试，死锁泄漏给调用方就是锁序缺陷的直接信号。
func testUserAuditTxCrossAdminConcurrent(t *testing.T, env Env) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	users := env.Storage.Users()

	a := createUser(t, env, repo.RoleAdmin)
	b := createUser(t, env, repo.RoleAdmin)

	const rounds = 5
	successes := 0
	for round := 0; round < rounds; round++ {
		// 上一轮被降权的一方在此恢复，保证每轮起手都是恰好 2 个 active admin。
		for _, id := range []uuid.UUID{a.ID, b.ID} {
			if _, err := users.UpdateRole(ctx, id, repo.RoleAdmin); err != nil {
				t.Fatalf("round %d: reset admin %v: %v", round, id, err)
			}
		}

		start := make(chan struct{})
		results := make(chan error, 2)
		for _, pair := range []struct{ actor, target uuid.UUID }{
			{a.ID, b.ID},
			{b.ID, a.ID},
		} {
			go func(actor, target uuid.UUID) {
				<-start
				results <- env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo) error {
					change, err := users.UpdateRole(ctx, target, repo.RoleUser)
					if err != nil {
						return err
					}
					return audit.Create(ctx, &repo.AdminAuditLog{
						OperatorID: &actor,
						TargetID:   &target,
						Action:     "user.role.update",
						Before:     map[string]string{"role": change.Before.Role},
						After:      map[string]string{"role": change.After.Role},
					})
				})
			}(pair.actor, pair.target)
		}
		close(start)

		success, lastAdmin := 0, 0
		for _, err := range collectResults(t, ctx, results, 2) {
			switch {
			case err == nil:
				success++
			case errors.Is(err, repo.ErrLastAdmin):
				lastAdmin++
			default:
				t.Fatalf("round %d: unexpected error leaked to caller (lock-order deadlock?): %v", round, err)
			}
		}
		if success != 1 || lastAdmin != 1 {
			t.Fatalf("round %d: success=%d, ErrLastAdmin=%d, want 1/1", round, success, lastAdmin)
		}
		successes += success
	}

	if rows := readAuditRows(t, env); len(rows) != successes {
		t.Fatalf("audit rows = %d, want %d (exactly one per successful change)", len(rows), successes)
	}
	if active := countActiveAdmins(t, ctx, env); active != 1 {
		t.Fatalf("active admins after rounds = %d, want 1", active)
	}
}
