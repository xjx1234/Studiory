package authservice

import (
	"context"
	"fmt"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/repo"
	"backend/internal/revocation"
	"backend/internal/service/domainerr"
	"backend/internal/session"
	"backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

// resetSvc 构造带会话吊销与验证码缓存的 service，返回底层实现以便断言 Redis 键。
func resetSvc(t *testing.T) (*AuthServiceImpl, *session.Store, *testutil.FakeUserRepo, redis.UniversalClient) {
	t.Helper()
	_, rdb := newTestRDB(t)
	users := testutil.NewFakeUserRepo()
	sess := session.NewStore(rdb, "test", true, time.Hour, true)
	pending := testutil.NewFakePendingRevocationRepo()
	svc, ok := New(users, NewRedisCacheStore(rdb),
		WithTokenIssuer(testTokenIssuer()),
		WithCodePrefix("test"),
		WithPasswordUpdater(revocation.NewPasswordWriter(&testutil.FakeUserAuditTx{Users: users, Pending: pending}, pending, revocation.NewRevoker(sess, rdb, "test", time.Hour), nil)),
		WithSessionStore(sess),
	).(*AuthServiceImpl)
	if !ok {
		t.Fatal("expected *AuthServiceImpl")
	}
	return svc, sess, users, rdb
}

// TestResetPassword_RevokesSessionsAndRotatesPassword 覆盖重置成功的主路径：
// 验证码被消费、全部会话失效、写入 uid 级吊销时间戳、旧密码不可登录、新密码可登录。
func TestResetPassword_RevokesSessionsAndRotatesPassword(t *testing.T) {
	svc, sess, users, rdb := resetSvc(t)
	ctx := context.Background()

	const phone = "13800138021"
	uid := seedPasswordUser(t, users, phone, "oldpass123")

	login, e := svc.Login(ctx, &auth.LoginRequest{
		GrantType: auth.GrantTypePassword, Phone: phone, Password: "oldpass123",
	})
	if e != nil {
		t.Fatalf("login: %+v", e)
	}
	claims, err := testTokenIssuer().ParseAccessToken(login.Tokens.AccessToken)
	if err != nil {
		t.Fatalf("parse access token: %v", err)
	}

	codeKey := svc.codeRedisKey("sms", phone)
	if err := rdb.Set(ctx, codeKey, "654321", codeExpiry).Err(); err != nil {
		t.Fatalf("seed code: %v", err)
	}

	if _, e := svc.ResetPassword(ctx, &ResetPasswordInput{
		Phone: phone, Code: "654321", NewPassword: "NewPass123",
	}); e != nil {
		t.Fatalf("ResetPassword: %+v", e)
	}

	// 验证码一次性消费
	if n, _ := rdb.Exists(ctx, codeKey).Result(); n != 0 {
		t.Error("verification code should be consumed after a successful reset")
	}
	// 会话吊销 + access token 吊销时间戳
	if sess.Validate(ctx, uid.String(), claims.SessionID) {
		t.Error("all sessions should be revoked after password reset")
	}
	revokeKey := fmt.Sprintf("%s:revoke:uid:%s", svc.codePrefix, uid.String())
	if n, _ := rdb.Exists(ctx, revokeKey).Result(); n != 1 {
		t.Errorf("revoke key %q should exist after reset, exists=%d", revokeKey, n)
	}

	// 旧密码失效
	if _, e := svc.Login(ctx, &auth.LoginRequest{
		GrantType: auth.GrantTypePassword, Phone: phone, Password: "oldpass123",
	}); !domainerr.IsCode(e, domainerr.CodeInvalidCredentials) {
		t.Errorf("login with old password = %+v, want CodeInvalidCredentials", e)
	}

	// 新密码可用
	after, e := svc.Login(ctx, &auth.LoginRequest{
		GrantType: auth.GrantTypePassword, Phone: phone, Password: "NewPass123",
	})
	if e != nil {
		t.Fatalf("login with new password: %+v", e)
	}
	if after.Tokens == nil || after.Tokens.AccessToken == "" {
		t.Fatal("expected tokens for login with the new password")
	}
}

// TestResetPassword_EmailChannel 验证邮箱渠道同样可用（查找走 GetByEmail）。
func TestResetPassword_EmailChannel(t *testing.T) {
	svc, _, users, rdb := resetSvc(t)
	ctx := context.Background()

	const email = "dev@example.com"
	hash, err := bcrypt.GenerateFromPassword([]byte("oldpass123"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	uid := uuid.New()
	users.Users[uid] = &repo.User{
		ID: uid, Email: strPtr(email), PasswordHash: strPtr(string(hash)),
		Nickname: "u", Role: repo.RoleUser, Status: repo.StatusActive,
	}

	codeKey := svc.codeRedisKey("email", email)
	if err := rdb.Set(ctx, codeKey, "654321", codeExpiry).Err(); err != nil {
		t.Fatalf("seed code: %v", err)
	}

	if _, e := svc.ResetPassword(ctx, &ResetPasswordInput{
		Email: email, Code: "654321", NewPassword: "NewPass123",
	}); e != nil {
		t.Fatalf("ResetPassword by email: %+v", e)
	}

	if _, e := svc.Login(ctx, &auth.LoginRequest{
		GrantType: auth.GrantTypePassword, Email: email, Password: "NewPass123",
	}); e != nil {
		t.Fatalf("login by email with new password: %+v", e)
	}
}

// TestResetPassword_WrongCodeCountsTowardLock 验证错误验证码计入账号级锁定：
// 连续错满阈值后即使拿到正确码也被拒绝，密码保持不变。
func TestResetPassword_WrongCodeCountsTowardLock(t *testing.T) {
	svc, _, users, rdb := resetSvc(t)
	ctx := context.Background()

	const phone = "13800138022"
	uid := seedPasswordUser(t, users, phone, "oldpass123")

	codeKey := svc.codeRedisKey("sms", phone)
	if err := rdb.Set(ctx, codeKey, "654321", codeExpiry).Err(); err != nil {
		t.Fatalf("seed code: %v", err)
	}

	for i := 0; i < loginMaxFailAttempts; i++ {
		_, e := svc.ResetPassword(ctx, &ResetPasswordInput{
			Phone: phone, Code: "000000", NewPassword: "NewPass123",
		})
		if !domainerr.IsCode(e, domainerr.CodeInvalidCode) {
			t.Fatalf("wrong attempt #%d = %+v, want CodeInvalidCode", i+1, e)
		}
	}

	// 锁定后即使是正确码也直接拒绝
	if _, e := svc.ResetPassword(ctx, &ResetPasswordInput{
		Phone: phone, Code: "654321", NewPassword: "NewPass123",
	}); !domainerr.IsCode(e, domainerr.CodeAccountLocked) {
		t.Fatalf("reset while locked = %+v, want CodeAccountLocked", e)
	}

	// 密码未被改动
	if hash := users.Users[uid].PasswordHash; hash == nil || bcrypt.CompareHashAndPassword([]byte(*hash), []byte("NewPass123")) == nil {
		t.Fatal("password must not change when verification fails")
	}
}

// TestResetPassword_UnknownAccountReturnsNotFound 验证「验码通过但账号不存在」返回 404，
// 且不会创建账号。
func TestResetPassword_UnknownAccountReturnsNotFound(t *testing.T) {
	svc, _, users, rdb := resetSvc(t)
	ctx := context.Background()

	const phone = "13800138023"
	codeKey := svc.codeRedisKey("sms", phone)
	if err := rdb.Set(ctx, codeKey, "654321", codeExpiry).Err(); err != nil {
		t.Fatalf("seed code: %v", err)
	}

	_, e := svc.ResetPassword(ctx, &ResetPasswordInput{
		Phone: phone, Code: "654321", NewPassword: "NewPass123",
	})
	if !domainerr.IsCode(e, domainerr.CodeLoginUserNotFound) {
		t.Fatalf("reset unknown account = %+v, want CodeLoginUserNotFound", e)
	}
	if len(users.Users) != 0 {
		t.Errorf("reset must not create users, got %d", len(users.Users))
	}
}

// TestResetPassword_ValidatesInput 验证入参边界：标识必须二选一，新密码不能为空。
func TestResetPassword_ValidatesInput(t *testing.T) {
	svc, _, _, _ := resetSvc(t)
	ctx := context.Background()

	cases := []struct {
		name string
		in   *ResetPasswordInput
	}{
		{"no identifier", &ResetPasswordInput{Code: "654321", NewPassword: "NewPass123"}},
		{"both identifiers", &ResetPasswordInput{Phone: "13800138024", Email: "dev@example.com", Code: "654321", NewPassword: "NewPass123"}},
		{"empty new password", &ResetPasswordInput{Phone: "13800138024", Code: "654321"}},
	}
	for _, tc := range cases {
		if _, e := svc.ResetPassword(ctx, tc.in); !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
			t.Errorf("%s = %+v, want CodeInvalidArgument", tc.name, e)
		}
	}
}

func TestResetPassword_OutboxFailureRollsBackAndConsumesCode(t *testing.T) {
	svc, sessions, users, rdb := resetSvc(t)
	ctx := context.Background()
	phone := "13800138031"
	id := seedPasswordUser(t, users, phone, "oldpass123")
	old := *users.Users[id].PasswordHash
	pending := testutil.NewFakePendingRevocationRepo()
	pending.Err = fmt.Errorf("outbox unavailable")
	svc.passwords = revocation.NewPasswordWriter(&testutil.FakeUserAuditTx{Users: users, Pending: pending}, pending, revocation.NewRevoker(sessions, rdb, "test", time.Hour), nil)
	if err := sessions.Register(ctx, id.String(), "old"); err != nil {
		t.Fatal(err)
	}
	key := svc.codeRedisKey("sms", phone)
	if err := rdb.Set(ctx, key, "654321", codeExpiry).Err(); err != nil {
		t.Fatal(err)
	}
	revoked, err := svc.ResetPassword(ctx, &ResetPasswordInput{Phone: phone, Code: "654321", NewPassword: "NewPass123"})
	if revoked || !domainerr.IsCode(err, domainerr.CodeInternal) {
		t.Fatalf("revoked=%v err=%v", revoked, err)
	}
	if *users.Users[id].PasswordHash != old || !sessions.Validate(ctx, id.String(), "old") {
		t.Fatal("rollback changed password or revoked session")
	}
	if rdb.Exists(ctx, key).Val() != 0 {
		t.Fatal("verified code must stay consumed on transaction failure")
	}
}

type resetFailingRevoker struct{}

func (resetFailingRevoker) RevokeUser(context.Context, string, time.Time) error {
	return fmt.Errorf("redis write unavailable")
}

func TestResetPassword_DeferredRevocation(t *testing.T) {
	svc, _, users, rdb := resetSvc(t)
	ctx := context.Background()
	phone := "13800138032"
	id := seedPasswordUser(t, users, phone, "oldpass123")
	pending := testutil.NewFakePendingRevocationRepo()
	svc.passwords = revocation.NewPasswordWriter(&testutil.FakeUserAuditTx{Users: users, Pending: pending}, pending, resetFailingRevoker{}, nil)
	if err := rdb.Set(ctx, svc.codeRedisKey("sms", phone), "654321", codeExpiry).Err(); err != nil {
		t.Fatal(err)
	}
	revoked, err := svc.ResetPassword(ctx, &ResetPasswordInput{Phone: phone, Code: "654321", NewPassword: "NewPass123"})
	if revoked || err != nil {
		t.Fatalf("revoked=%v err=%v", revoked, err)
	}
	if len(pending.Rows) != 1 || pending.Rows[id] == nil {
		t.Fatal("missing durable task")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(*users.Users[id].PasswordHash), []byte("NewPass123")); err != nil {
		t.Fatal(err)
	}
}
