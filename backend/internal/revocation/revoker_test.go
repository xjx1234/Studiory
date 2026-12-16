package revocation

import (
	"context"
	"strconv"
	"testing"
	"time"

	"backend/internal/session"

	"github.com/google/uuid"
)

// TestRevoker_WritesCanonicalKeyAndBoundary 吊销键必须写在 canonical UUID 上，
// 且值是任务边界（秒），不是执行时刻：中间件读的是 JWT 里的 canonical uid，
// 写错形式等于「吊销成功但没人读」。
func TestRevoker_WritesCanonicalKeyAndBoundary(t *testing.T) {
	ctx := context.Background()
	mr, sessions, revoker := newTestRevoker(t)

	userID := uuid.New().String()
	sid := session.NewSessionID()
	mustRegister(t, sessions, userID, sid)
	boundary := time.UnixMilli(sessionCreatedMs(t, mr, sid))

	if err := revoker.RevokeUser(ctx, "{"+userID+"}", boundary); err != nil {
		t.Fatalf("RevokeUser: %v", err)
	}

	if !mr.Exists("test:revoke:uid:" + userID) {
		t.Errorf("revoke key test:revoke:uid:%s missing", userID)
	}
	if got, err := mr.Get("test:revoke:uid:" + userID); err != nil {
		t.Fatalf("read revoke key: %v", err)
	} else if got != strconv.FormatInt(boundary.UnixMilli(), 10) {
		t.Errorf("revoke boundary = %s, want %d", got, boundary.UnixMilli())
	}
	if sessions.Validate(ctx, userID, sid) {
		t.Error("session created before boundary survived RevokeUser")
	}
}

// TestRevoker_KeepsSessionsAfterBoundary 同一边界重复执行只影响边界之前的会话：
// 补偿重试、多副本并发执行都不会踢掉权限变更之后的新登录。
func TestRevoker_KeepsSessionsAfterBoundary(t *testing.T) {
	ctx := context.Background()
	mr, sessions, revoker := newTestRevoker(t)

	userID := uuid.New().String()
	oldSid := session.NewSessionID()
	mustRegister(t, sessions, userID, oldSid)
	boundary := time.UnixMilli(sessionCreatedMs(t, mr, oldSid))

	time.Sleep(5 * time.Millisecond)
	newSid := session.NewSessionID()
	mustRegister(t, sessions, userID, newSid)

	// 重复执行两次：结果必须一致，不能因为「又跑了一遍」把新会话带走。
	for i := 0; i < 2; i++ {
		if err := revoker.RevokeUser(ctx, userID, boundary); err != nil {
			t.Fatalf("RevokeUser #%d: %v", i, err)
		}
	}
	if sessions.Validate(ctx, userID, oldSid) {
		t.Error("old session survived")
	}
	if !sessions.Validate(ctx, userID, newSid) {
		t.Error("session created after the boundary was revoked（重复执行不再幂等）")
	}
}

// TestRevoker_BoundaryOnlyMovesForward 乱序任务不能把边界推回过去：
// 否则 iat 落在两边界之间的 token 会被重新放行。
func TestRevoker_BoundaryOnlyMovesForward(t *testing.T) {
	ctx := context.Background()
	mr, _, revoker := newTestRevoker(t)
	userID := uuid.New().String()

	later := time.Now().Add(time.Minute)
	earlier := later.Add(-time.Minute)
	for _, b := range []time.Time{later, earlier} {
		if err := revoker.RevokeUser(ctx, userID, b); err != nil {
			t.Fatalf("RevokeUser(%v): %v", b, err)
		}
	}

	got, err := mr.Get("test:revoke:uid:" + userID)
	if err != nil {
		t.Fatalf("read revoke key: %v", err)
	}
	if want := strconv.FormatInt(later.UnixMilli(), 10); got != want {
		t.Fatalf("revoke boundary = %s, want %s（较旧的边界覆盖了较新的）", got, want)
	}
}

// TestRevoker_ReportsRedisFailure 吊销失败必须返回错误，调用方据此保留 outbox 行；
// 静默返回 nil 会让「Redis 挂了」看起来像「已吊销」。
func TestRevoker_ReportsRedisFailure(t *testing.T) {
	mr, _, revoker := newTestRevoker(t)
	mr.Close()

	if err := revoker.RevokeUser(context.Background(), uuid.New().String(), time.Now()); err == nil {
		t.Fatal("RevokeUser = nil, want error when Redis is unavailable")
	}
}

// TestRevoker_NilDependenciesAreNoops 单测装配常只给一半依赖（如只看 revoke 键）：
// 缺的那一半跳过，不能 panic。
func TestRevoker_NilDependenciesAreNoops(t *testing.T) {
	if err := NewRevoker(nil, nil, "test", time.Hour).RevokeUser(context.Background(), uuid.New().String(), time.Now()); err != nil {
		t.Fatalf("RevokeUser with nil deps = %v, want nil", err)
	}
}
