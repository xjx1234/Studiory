package revocation

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testutil"

	"github.com/google/uuid"
)

type passwordRevokeFunc func(context.Context, string, time.Time) error

func (f passwordRevokeFunc) RevokeUser(ctx context.Context, id string, at time.Time) error {
	return f(ctx, id, at)
}

func TestPasswordWriter_TransactionFailures(t *testing.T) {
	for _, stage := range []string{"begin", "password", "outbox", "unconfigured"} {
		t.Run(stage, func(t *testing.T) {
			id := uuid.New()
			old := "old hash"
			users := testutil.NewFakeUserRepo()
			users.Users[id] = &repo.User{ID: id, PasswordHash: &old}
			pending := testutil.NewFakePendingRevocationRepo()
			tx := &testutil.FakeUserAuditTx{Users: users, Pending: pending}
			failure := errors.New("database unavailable")
			switch stage {
			case "begin":
				tx.BeginErr = failure
			case "password":
				users.UpdatePasswordErr = failure
			case "outbox":
				pending.Err = failure
			}
			calls := 0
			w := NewPasswordWriter(tx, pending, passwordRevokeFunc(func(context.Context, string, time.Time) error { calls++; return nil }), nil)
			if stage == "unconfigured" {
				w.tx = nil
			}
			revoked, err := w.UpdatePassword(context.Background(), id, "new hash")
			if err == nil || revoked {
				t.Fatalf("revoked=%v err=%v", revoked, err)
			}
			if *users.Users[id].PasswordHash != old || len(pending.Rows) != 0 || calls != 0 {
				t.Fatal("failure must preserve password, leave no task and never revoke")
			}
		})
	}
}

func TestPasswordWriter_RetryAfterRestartPreservesNewSession(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	old := "old hash"
	users := testutil.NewFakeUserRepo()
	users.Users[id] = &repo.User{ID: id, PasswordHash: &old}
	pending := testutil.NewFakePendingRevocationRepo()
	mr, sessions, revoker := newTestRevoker(t)
	mustRegister(t, sessions, id.String(), "old")
	// Redis 命令报错但保留已有会话，模拟写入失败。
	mr.SetError("ERR unavailable")
	writer := NewPasswordWriter(&testutil.FakeUserAuditTx{Users: users, Pending: pending}, pending, revoker, nil)
	revoked, err := writer.UpdatePassword(ctx, id, "new hash")
	if err != nil || revoked || *users.Users[id].PasswordHash != "new hash" || len(pending.Rows) != 1 {
		t.Fatalf("revoked=%v err=%v tasks=%d", revoked, err, len(pending.Rows))
	}
	task := *pending.Rows[id]
	mr.SetError("")
	mustRegister(t, sessions, id.String(), "new")
	// 明确放在边界之后，避免真实时钟在同毫秒内导致不稳定。
	if err := mr.Set("test:session:new", fmt.Sprintf("%s|%d", id, task.BoundaryAt.UnixMilli()+1)); err != nil {
		t.Fatal(err)
	}
	// 丢弃请求对象，新的补偿器只依赖保留的仓储任务。
	worker := NewCompensator(pending, revoker)
	stats := worker.ReconcileOnce(ctx)
	if stats.Err != nil || stats.Revoked != 1 || stats.Failed != 0 || len(pending.Rows) != 0 {
		t.Fatalf("stats=%+v tasks=%d", stats, len(pending.Rows))
	}
	if sessions.Validate(ctx, id.String(), "old") {
		t.Fatal("old session survived")
	}
	if !sessions.Validate(ctx, id.String(), "new") {
		t.Fatal("new session was revoked")
	}
	if ok, err := sessions.CheckAccess(ctx, id.String(), "new", &task.BoundaryAt); err != nil || !ok {
		t.Fatalf("new access ok=%v err=%v", ok, err)
	}
}

func TestPasswordWriter_DeleteFailureAndNewerRequest(t *testing.T) {
	for _, mode := range []string{"delete failure", "new request", "missing revoker"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			id := uuid.New()
			users := testutil.NewFakeUserRepo()
			users.Users[id] = &repo.User{ID: id}
			pending := testutil.NewFakePendingRevocationRepo()
			tx := &testutil.FakeUserAuditTx{Users: users, Pending: pending}
			var newer uuid.UUID
			var revoker UserRevoker = passwordRevokeFunc(func(ctx context.Context, _ string, at time.Time) error {
				if *users.Users[id].PasswordHash != "new hash" || pending.Rows[id] == nil {
					t.Fatal("revocation before commit")
				}
				if mode == "new request" {
					task, err := pending.Upsert(ctx, id, at.Add(time.Second))
					if err != nil {
						t.Fatal(err)
					}
					newer = task.RequestID
				}
				return nil
			})
			if mode == "delete failure" {
				pending.FailDelete = errors.New("delete failed")
			}
			if mode == "missing revoker" {
				revoker = nil
			}
			revoked, err := NewPasswordWriter(tx, pending, revoker, nil).UpdatePassword(ctx, id, "new hash")
			if err != nil || revoked != (mode != "missing revoker") || len(pending.Rows) != 1 {
				t.Fatalf("revoked=%v err=%v tasks=%d", revoked, err, len(pending.Rows))
			}
			if mode == "new request" && pending.Rows[id].RequestID != newer {
				t.Fatal("deleted newer request")
			}
		})
	}
}
