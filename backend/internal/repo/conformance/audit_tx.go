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
		{"UserAuditTxPendingRevocationUpsertIsIdempotent", testUserAuditTxPendingRevocationUpsertIsIdempotent},
	})
}

func testUserAuditTxCommit(t *testing.T, env Env) {
	ctx := context.Background()
	operator := createUser(t, env, repo.RoleAdmin)
	target := createUser(t, env, repo.RoleUser)

	err := env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo, _ repo.PendingRevocationRepo) error {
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
	err := env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo, pending repo.PendingRevocationRepo) error {
		if _, err := users.UpdateStatus(ctx, target.ID, repo.StatusDisabled); err != nil {
			return err
		}
		// 吊销任务也必须随事务回滚：它是「变更已提交、缓存还没吊销」的补偿凭据，
		// 变更没落地却留下补偿行，会让补偿器去吊销一次不存在的权限变更。
		if _, err := pending.Upsert(ctx, target.ID, time.Now()); err != nil {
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
	if pending := mustListPending(t, env); len(pending) != 0 {
		t.Fatalf("pending revocations after rollback = %d, want 0 (补偿任务必须随事务回滚)", len(pending))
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
				results <- env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo, _ repo.PendingRevocationRepo) error {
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

// mustListPending 读出全部待补偿吊销行（无参查询，避开两种方言的占位符差异）。
// due 取远未来：本文件只关心行的内容与版本，调度过滤由补偿器单测覆盖。
func mustListPending(t *testing.T, env Env) []*repo.PendingRevocation {
	t.Helper()
	rows, err := env.Storage.PendingRevocations().List(context.Background(), time.Now().Add(time.Hour), 0)
	if err != nil {
		t.Fatalf("list pending revocations: %v", err)
	}
	return rows
}

// testUserAuditTxPendingRevocationUpsertIsIdempotent 锁定 outbox 的三条硬约束：
//  1. 同一用户重复登记只保留一行，version 递增（MySQL 1213 整事务重试就是这么发生的）；
//  2. Delete / RecordAttempt 带 request_id 条件——旧任务收尾不能删掉/改写新任务的请求；
//  3. 删除后重新登记时 version 会回到 1，但 request_id 必须是新的，
//     否则持有旧 request_id 的 worker 会把重建后的新请求误删（版本号重用缺口）。
func testUserAuditTxPendingRevocationUpsertIsIdempotent(t *testing.T, env Env) {
	ctx := context.Background()
	operator := createUser(t, env, repo.RoleAdmin)
	target := createUser(t, env, repo.RoleUser)

	var (
		first  *repo.PendingRevocation
		second *repo.PendingRevocation
	)
	err := env.Storage.WithUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo, pending repo.PendingRevocationRepo) error {
		change, err := users.UpdateStatus(ctx, target.ID, repo.StatusDisabled)
		if err != nil {
			return err
		}
		if first, err = pending.Upsert(ctx, target.ID, time.Now()); err != nil {
			return err
		}
		if second, err = pending.Upsert(ctx, target.ID, time.Now().Add(time.Second)); err != nil {
			return err
		}
		return audit.Create(ctx, &repo.AdminAuditLog{
			OperatorID: &operator.ID,
			TargetID:   &target.ID,
			Action:     "user.status.update",
			Before:     map[string]string{"status": change.Before.Status},
			After:      map[string]string{"status": change.After.Status},
		})
	})
	if err != nil {
		t.Fatalf("WithUserAuditTx: %v", err)
	}
	if first.Version != 1 || second.Version != 2 {
		t.Fatalf("versions = %d/%d, want 1/2 (重复登记必须推进版本)", first.Version, second.Version)
	}
	if first.RequestID == second.RequestID {
		t.Fatalf("request_id 未换发：%v（任务身份必须每次登记都不同）", first.RequestID)
	}

	rows := mustListPending(t, env)
	if len(rows) != 1 {
		t.Fatalf("pending revocations = %d, want 1 (同一用户合并成一行)", len(rows))
	}
	if rows[0].Version != 2 || rows[0].RequestID != second.RequestID {
		t.Fatalf("stored row = %+v, want version=2 request_id=%v", rows[0], second.RequestID)
	}
	if !rows[0].BoundaryAt.After(first.BoundaryAt) {
		t.Errorf("boundary = %v, want later than first %v", rows[0].BoundaryAt, first.BoundaryAt)
	}

	// 旧任务收尾必须是空操作：否则旧任务的 Delete 会删掉新请求，新会话再也没人吊销。
	if err := env.Storage.PendingRevocations().Delete(ctx, target.ID, first.RequestID); err != nil {
		t.Fatalf("stale Delete: %v", err)
	}
	if rows = mustListPending(t, env); len(rows) != 1 || rows[0].RequestID != second.RequestID {
		t.Fatalf("stale delete removed the newer request: %+v", rows)
	}
	if err := env.Storage.PendingRevocations().RecordAttempt(ctx, target.ID, first.RequestID, "stale", time.Now(), time.Now()); err != nil {
		t.Fatalf("stale RecordAttempt: %v", err)
	}
	rows = mustListPending(t, env)
	if rows[0].Attempts != 0 || rows[0].LastError != "" {
		t.Fatalf("stale RecordAttempt mutated newer row: %+v", rows[0])
	}

	// 当前任务记账后删除：两个引擎都必须真的把行删掉（而不是只更新）。
	if err := env.Storage.PendingRevocations().RecordAttempt(ctx, target.ID, second.RequestID, "redis down", time.Now(), time.Now()); err != nil {
		t.Fatalf("RecordAttempt: %v", err)
	}
	rows = mustListPending(t, env)
	if len(rows) != 1 || rows[0].Attempts != 1 || rows[0].LastError != "redis down" {
		t.Fatalf("after RecordAttempt: %+v, want attempts=1 last_error=%q", rows, "redis down")
	}
	if err := env.Storage.PendingRevocations().Delete(ctx, target.ID, second.RequestID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if rows = mustListPending(t, env); len(rows) != 0 {
		t.Fatalf("pending revocations after delete = %d, want 0", len(rows))
	}

	// 删除后重新登记：version 回到 1，但 request_id 必须换新。
	recreated, err := env.Storage.PendingRevocations().Upsert(ctx, target.ID, time.Now())
	if err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if recreated.Version != 1 {
		t.Errorf("recreated version = %d, want 1（版本会重用，所以它不能承担任务身份）", recreated.Version)
	}
	if recreated.RequestID == second.RequestID {
		t.Fatal("request_id reused after delete: 旧 worker 会误删重建后的任务")
	}
	// 持有旧 request_id 的 worker 收尾：必须是空操作。
	if err := env.Storage.PendingRevocations().Delete(ctx, target.ID, second.RequestID); err != nil {
		t.Fatalf("stale Delete after recreate: %v", err)
	}
	rows = mustListPending(t, env)
	if len(rows) != 1 || rows[0].RequestID != recreated.RequestID {
		t.Fatalf("旧 request_id 删掉了重建后的任务: %+v", rows)
	}
	if err := env.Storage.PendingRevocations().Delete(ctx, target.ID, recreated.RequestID); err != nil {
		t.Fatalf("Delete recreated: %v", err)
	}
}
