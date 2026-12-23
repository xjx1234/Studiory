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
		{"RevocationTimestampsPreserveInstant", testRevocationTimestampsPreserveInstant},
		{"RevocationBacklogCounts", testRevocationBacklogCounts},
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

// 故意混用时区：即使 CI 和数据库都在 UTC，也能发现 DATETIME 丢失时区偏移的错误。
func testRevocationTimestampsPreserveInstant(t *testing.T, env Env) {
	ctx := t.Context()
	uid := createUser(t, env, repo.RoleUser).ID
	pending := env.Storage.PendingRevocations()
	boundary := time.Date(2026, time.December, 17, 12, 0, 0, 123456000, time.FixedZone("UTC+8", 8*60*60))
	task, err := pending.Upsert(ctx, uid, boundary)
	if err != nil {
		t.Fatal(err)
	}
	if !task.BoundaryAt.Equal(boundary) || !task.RequestedAt.Equal(boundary) || !task.NextAttemptAt.Equal(boundary) {
		t.Fatalf("upsert must preserve instant %v: %+v", boundary, task)
	}
	assertDue := func(due time.Time, want int) []*repo.PendingRevocation {
		t.Helper()
		rows, err := pending.List(ctx, due, 0)
		if err != nil || len(rows) != want {
			t.Fatalf("list at %v: rows=%d want=%d err=%v", due, len(rows), want, err)
		}
		return rows
	}
	assertDue(boundary.UTC().Add(-time.Microsecond), 0)
	assertDue(boundary.UTC(), 1)
	at, next := boundary.Add(time.Second), boundary.Add(30*time.Second)
	if err := pending.RecordAttempt(ctx, uid, task.RequestID, "redis unavailable", at, next); err != nil {
		t.Fatal(err)
	}
	assertDue(next.Add(-time.Microsecond), 0)
	row := assertDue(next, 1)[0]
	if row.Attempts != 1 || row.LastAttemptAt == nil || !row.LastAttemptAt.Equal(at) || !row.NextAttemptAt.Equal(next) || !row.BoundaryAt.Equal(boundary) {
		t.Fatalf("retry must preserve instants: %+v, want attempted at %v, next at %v", row, at, next)
	}
}

// 同一份用例校验 PostgreSQL/MySQL 对空表、到期边界和退避任务的聚合口径。
func testRevocationBacklogCounts(t *testing.T, env Env) {
	ctx := t.Context()
	pending := env.Storage.PendingRevocations()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	assertCounts := func(total, due int64) {
		t.Helper()
		gotTotal, gotDue, err := pending.Counts(ctx, now)
		if err != nil || gotTotal != total || gotDue != due {
			t.Fatalf("Counts: got %d/%d err=%v, want %d/%d", gotTotal, gotDue, err, total, due)
		}
	}
	assertCounts(0, 0)
	for i := 0; i < 170; i++ {
		in := newUserParams(repo.RoleUser)
		in.Phone = nil // 只用 UUID 邮箱，避免批量创建时随机手机号偶然重复。
		uid := mustCreateUser(t, env, in).ID
		row, err := pending.Upsert(ctx, uid, now)
		if err != nil {
			t.Fatal(err)
		}
		if i >= 150 {
			if err := pending.RecordAttempt(ctx, uid, row.RequestID, "retry", now, now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := pending.List(ctx, now, 100)
	if err != nil || len(rows) != 100 {
		t.Fatalf("List: len=%d err=%v", len(rows), err)
	}
	assertCounts(170, 150)
	now = now.Add(-time.Second)
	assertCounts(170, 0)
	now = now.Add(61 * time.Second)
	assertCounts(170, 170)
}
