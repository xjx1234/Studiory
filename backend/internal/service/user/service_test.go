package userservice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/revocation"
	"backend/internal/service/domainerr"
	"backend/internal/session"
	"backend/internal/testutil"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

func TestWithLoggerOption(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo(), WithLogger(zap.NewNop()))
	if svc == nil {
		t.Fatal("expected non-nil service")
	}
}

func TestGetProfile_IncludesEmail(t *testing.T) {
	id := uuid.New()
	email := "a@example.com"
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, Email: &email, Nickname: "n", Role: repo.RoleUser}
	svc := New(fakeRepo)

	profile, e := svc.GetProfile(context.Background(), id.String())
	if e != nil {
		t.Fatalf("GetProfile: %+v", e)
	}
	if profile.Email != email {
		t.Fatalf("Email = %q, want %q", profile.Email, email)
	}
}

// strPtr 构造 PATCH 语义下的「显式传值」指针。
func strPtr(s string) *string { return &s }

func TestUpdateProfile(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{
		ID:       id,
		Nickname: "旧昵称",
		Avatar:   "",
		Role:     repo.RoleUser,
	}

	svc := New(fakeRepo)

	profile, e := svc.UpdateProfile(context.Background(), id.String(), &UpdateProfileInput{
		Nickname: strPtr("新昵称"),
		Avatar:   strPtr("https://example.com/a.png"),
	})
	if e != nil {
		t.Fatalf("update failed: %+v", e)
	}
	if profile.Nickname != "新昵称" || profile.Avatar != "https://example.com/a.png" {
		t.Fatalf("unexpected profile: %+v", profile)
	}
}

// TestUpdateProfile_ExplicitEmptyAvatarClears 是清空语义回归：
// 显式传空串必须清空 avatar，而「未提供（nil）」才保留旧值。
func TestUpdateProfile_ExplicitEmptyAvatarClears(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, Nickname: "旧昵称", Avatar: "old.png", Role: repo.RoleUser}

	svc := New(fakeRepo)

	profile, e := svc.UpdateProfile(context.Background(), id.String(), &UpdateProfileInput{Avatar: strPtr("")})
	if e != nil {
		t.Fatalf("update failed: %+v", e)
	}
	if profile.Avatar != "" {
		t.Fatalf("avatar = %q, want cleared", profile.Avatar)
	}
	if profile.Nickname != "旧昵称" {
		t.Fatalf("nickname changed unexpectedly: %+v", profile)
	}
}

func TestUpdateProfile_EmptyFieldsKeepOldValues(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, Nickname: "旧昵称", Avatar: "old.png", Role: repo.RoleUser}

	svc := New(fakeRepo)

	profile, e := svc.UpdateProfile(context.Background(), id.String(), &UpdateProfileInput{})
	if e != nil {
		t.Fatalf("update failed: %+v", e)
	}
	if profile.Nickname != "旧昵称" || profile.Avatar != "old.png" {
		t.Fatalf("expected old values preserved, got: %+v", profile)
	}
}

func TestUpdateProfile_InvalidUserID(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())

	_, e := svc.UpdateProfile(context.Background(), "not-a-uuid", &UpdateProfileInput{Nickname: strPtr("x")})
	if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestUpdateProfile_NilInput(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id}
	svc := New(fakeRepo)

	_, e := svc.UpdateProfile(context.Background(), id.String(), nil)
	if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestUpdateProfile_InvalidAvatarURLRejected(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, Nickname: "n", Avatar: "https://example.com/old.png"}
	svc := New(fakeRepo)

	for _, bad := range []string{
		"http://example.com/a.png",
		"javascript:alert(1)",
		"data:text/html,<script>",
		"relative/path.png",
		"https:///no-host.png",
	} {
		_, e := svc.UpdateProfile(context.Background(), id.String(), &UpdateProfileInput{Avatar: strPtr(bad)})
		if !domainerr.IsCode(e, domainerr.CodeValidation) {
			t.Errorf("avatar=%q: expected CodeValidation, got %+v", bad, e)
		}
	}
	if fakeRepo.Users[id].Avatar != "https://example.com/old.png" {
		t.Fatalf("rejected avatar mutated stored value to %q", fakeRepo.Users[id].Avatar)
	}
}

func TestUpdateProfile_UserNotFound(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())

	_, e := svc.UpdateProfile(context.Background(), uuid.New().String(), &UpdateProfileInput{Nickname: strPtr("x")})
	if !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestUpdateProfile_NicknameOnlyDoesNotPreRead(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, Nickname: "old", Avatar: "https://example.com/current.png"}
	fakeRepo.GetByIDErr = errors.New("PATCH must not merge a stale profile snapshot")
	profile, err := New(fakeRepo).UpdateProfile(t.Context(), id.String(), &UpdateProfileInput{Nickname: strPtr("")})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Nickname != "" || profile.Avatar != "https://example.com/current.png" {
		t.Fatalf("unexpected profile after clearing nickname: %+v", profile)
	}
}

func TestUpdateProfile_UpdateInternalError(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id}
	fakeRepo.UpdateProfileErr = errors.New("db down")
	svc := New(fakeRepo)

	_, e := svc.UpdateProfile(context.Background(), id.String(), &UpdateProfileInput{Nickname: strPtr("x")})
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestUpdateProfile_UpdateReturnsNotFound(t *testing.T) {
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id}
	fakeRepo.UpdateProfileErr = repo.ErrNotFound
	svc := New(fakeRepo)

	_, e := svc.UpdateProfile(context.Background(), id.String(), &UpdateProfileInput{Nickname: strPtr("x")})
	if !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestGetProfile_Success(t *testing.T) {
	id := uuid.New()
	phone := "13800138000"
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, Nickname: "小明", Phone: &phone, Role: repo.RoleUser}
	svc := New(fakeRepo)

	profile, e := svc.GetProfile(context.Background(), id.String())
	if e != nil {
		t.Fatalf("GetProfile: %+v", e)
	}
	if profile.Nickname != "小明" || profile.Phone != phone {
		t.Fatalf("unexpected profile: %+v", profile)
	}
}

func TestGetProfile_InvalidUserID(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())

	_, e := svc.GetProfile(context.Background(), "not-a-uuid")
	if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestGetProfile_NotFound(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())

	_, e := svc.GetProfile(context.Background(), uuid.New().String())
	if !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestGetProfile_InternalError(t *testing.T) {
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.GetByIDErr = errors.New("db down")
	svc := New(fakeRepo)

	_, e := svc.GetProfile(context.Background(), uuid.New().String())
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func hashPassword(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	return string(h)
}

func TestChangePassword_Success(t *testing.T) {
	id := uuid.New()
	hash := hashPassword(t, "OldPass123")
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	revoked, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{
		OldPassword: "OldPass123",
		NewPassword: "NewPass456",
	})
	if e != nil {
		t.Fatalf("ChangePassword: %+v", e)
	}
	if !revoked {
		t.Errorf("revoked = false, want true when no external store is configured")
	}

	updated := fakeRepo.Users[id]
	if err := bcrypt.CompareHashAndPassword([]byte(*updated.PasswordHash), []byte("NewPass456")); err != nil {
		t.Fatalf("new password hash mismatch: %v", err)
	}
}

func TestChangePassword_NilOrEmptyInput(t *testing.T) {
	id := uuid.New()
	svc := New(testutil.NewFakeUserRepo())

	cases := []*ChangePasswordInput{
		nil,
		{},
		{OldPassword: "only-old"},
		{NewPassword: "only-new"},
	}
	for _, in := range cases {
		_, e := svc.ChangePassword(context.Background(), id.String(), in)
		if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
			t.Errorf("input=%+v: expected invalid_argument, got %+v", in, e)
		}
	}
}

func TestChangePassword_InvalidUserID(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())

	_, e := svc.ChangePassword(context.Background(), "not-a-uuid", &ChangePasswordInput{OldPassword: "a", NewPassword: "b"})
	if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestChangePassword_UserNotFound(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())

	_, e := svc.ChangePassword(context.Background(), uuid.New().String(), &ChangePasswordInput{OldPassword: "a", NewPassword: "b"})
	if !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestChangePassword_LookupInternalError(t *testing.T) {
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.GetByIDErr = errors.New("db down")
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	_, e := svc.ChangePassword(context.Background(), uuid.New().String(), &ChangePasswordInput{OldPassword: "a", NewPassword: "b"})
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestChangePassword_NoPasswordHashSet(t *testing.T) {
	// OAuth-only 用户，没有设置过密码。
	id := uuid.New()
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id}
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	_, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{OldPassword: "a", NewPassword: "b"})
	if !domainerr.IsCode(e, domainerr.CodeInvalidCredentials) {
		t.Fatalf("expected invalid_credentials, got %+v", e)
	}
}

func TestChangePassword_EmptyPasswordHashSet(t *testing.T) {
	id := uuid.New()
	empty := ""
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &empty}
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	_, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{OldPassword: "a", NewPassword: "b"})
	if !domainerr.IsCode(e, domainerr.CodeInvalidCredentials) {
		t.Fatalf("expected invalid_credentials, got %+v", e)
	}
}

func TestChangePassword_WrongOldPassword(t *testing.T) {
	id := uuid.New()
	hash := hashPassword(t, "CorrectOld1")
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	_, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{
		OldPassword: "WrongOld1",
		NewPassword: "NewPass456",
	})
	if !domainerr.IsCode(e, domainerr.CodeWrongPassword) {
		t.Fatalf("expected wrong_password, got %+v", e)
	}
}

func TestChangePassword_SamePassword(t *testing.T) {
	id := uuid.New()
	hash := hashPassword(t, "SamePass123")
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	_, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{
		OldPassword: "SamePass123",
		NewPassword: "SamePass123",
	})
	if !domainerr.IsCode(e, domainerr.CodeSamePassword) {
		t.Fatalf("expected same_password, got %+v", e)
	}
}

func TestChangePassword_UpdateInternalError(t *testing.T) {
	id := uuid.New()
	hash := hashPassword(t, "OldPass123")
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}
	fakeRepo.UpdatePasswordErr = errors.New("db down")
	svc := New(fakeRepo, passwordOption(fakeRepo, nil, nil))

	_, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{
		OldPassword: "OldPass123",
		NewPassword: "NewPass456",
	})
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestChangePassword_RevokesSessionsAndAccessTokens(t *testing.T) {
	id := uuid.New()
	hash := hashPassword(t, "OldPass123")
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	sessions := session.NewStore(rdb, "test", true, time.Hour, true)
	if err := sessions.Register(context.Background(), id.String(), "session-1"); err != nil {
		t.Fatalf("Register: %v", err)
	}

	svc := New(fakeRepo, passwordOption(fakeRepo, sessions, rdb))

	_, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{
		OldPassword: "OldPass123",
		NewPassword: "NewPass456",
	})
	if e != nil {
		t.Fatalf("ChangePassword: %+v", e)
	}

	if sessions.Validate(context.Background(), id.String(), "session-1") {
		t.Error("expected session to be revoked after password change")
	}

	revokeKey := "test:revoke:uid:" + id.String()
	if exists, _ := rdb.Exists(context.Background(), revokeKey).Result(); exists == 0 {
		t.Error("expected access-token revoke marker to be set after password change")
	}
}

// TestChangePassword_NormalizesUserIDForRevocation 验证改密吊销用的键名与 JWT claim 的形式无关：
// 传入大写/urn 形式的 userID 时，revoke:uid 仍写在 canonical UUID 上，会话也被真正吊销。
func TestChangePassword_NormalizesUserIDForRevocation(t *testing.T) {
	forms := []func(string) string{
		strings.ToUpper,
		func(s string) string { return "{" + s + "}" },
		func(s string) string { return "urn:uuid:" + s },
	}

	for _, mutate := range forms {
		id := uuid.New()
		canonical := id.String()
		in := mutate(canonical)

		hash := hashPassword(t, "OldPass123")
		fakeRepo := testutil.NewFakeUserRepo()
		fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}

		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		sessions := session.NewStore(rdb, "test", true, time.Hour, true)
		if err := sessions.Register(context.Background(), canonical, "session-1"); err != nil {
			t.Fatalf("Register: %v", err)
		}

		svc := New(fakeRepo, passwordOption(fakeRepo, sessions, rdb))

		_, e := svc.ChangePassword(context.Background(), in, &ChangePasswordInput{
			OldPassword: "OldPass123",
			NewPassword: "NewPass456",
		})
		if e != nil {
			t.Fatalf("ChangePassword(%q): %+v", in, e)
		}

		if sessions.Validate(context.Background(), canonical, "session-1") {
			t.Errorf("ChangePassword(%q) left the canonical session alive", in)
		}
		if !mr.Exists("test:revoke:uid:" + canonical) {
			t.Errorf("ChangePassword(%q) did not write the canonical revoke key", in)
		}
		if in != canonical && mr.Exists("test:revoke:uid:"+in) {
			t.Errorf("ChangePassword(%q) wrote a non-canonical revoke key that no reader looks up", in)
		}
	}
}

func TestChangePassword_RevokeErrorsReportedButDoNotFailRequest(t *testing.T) {
	// sessions/rdb 均已关闭连接：Revoke 操作会报错。改密本身已落库，因此仍然成功，
	// 但 sessions_revoked 必须为 false，让调用方知道旧会话可能还在。
	id := uuid.New()
	hash := hashPassword(t, "OldPass123")
	fakeRepo := testutil.NewFakeUserRepo()
	fakeRepo.Users[id] = &repo.User{ID: id, PasswordHash: &hash}

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	sessions := session.NewStore(rdb, "test", true, time.Hour, true)
	mr.Close()

	svc := New(fakeRepo, passwordOption(fakeRepo, sessions, rdb))

	revoked, e := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{
		OldPassword: "OldPass123",
		NewPassword: "NewPass456",
	})
	if e != nil {
		t.Fatalf("expected ChangePassword to succeed despite revoke errors, got %+v", e)
	}
	if revoked {
		t.Error("revoked = true, want false when Redis is unavailable")
	}
}

func passwordOption(users *testutil.FakeUserRepo, sessions *session.Store, rdb redis.UniversalClient) Option {
	pending := testutil.NewFakePendingRevocationRepo()
	return WithPasswordUpdater(revocation.NewPasswordWriter(&testutil.FakeUserAuditTx{Users: users, Pending: pending}, pending, revocation.NewRevoker(sessions, rdb, "test", time.Hour), nil))
}

func TestChangePassword_OutboxFailureRollsBack(t *testing.T) {
	id := uuid.New()
	old := hashPassword(t, "OldPass123")
	users := testutil.NewFakeUserRepo()
	users.Users[id] = &repo.User{ID: id, PasswordHash: &old}
	pending := testutil.NewFakePendingRevocationRepo()
	pending.Err = errors.New("outbox unavailable")
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	sessions := session.NewStore(rdb, "test", true, time.Hour, true)
	if err := sessions.Register(context.Background(), id.String(), "old"); err != nil {
		t.Fatal(err)
	}
	writer := revocation.NewPasswordWriter(&testutil.FakeUserAuditTx{Users: users, Pending: pending}, pending, revocation.NewRevoker(sessions, rdb, "test", time.Hour), nil)
	svc := New(users, WithPasswordUpdater(writer))
	revoked, err := svc.ChangePassword(context.Background(), id.String(), &ChangePasswordInput{OldPassword: "OldPass123", NewPassword: "NewPass456"})
	if !domainerr.IsCode(err, domainerr.CodeInternal) || revoked {
		t.Fatalf("revoked=%v err=%v", revoked, err)
	}
	if *users.Users[id].PasswordHash != old || !sessions.Validate(context.Background(), id.String(), "old") {
		t.Fatal("failed transaction changed password or revoked session")
	}
}

func TestChangePassword_MissingUpdaterFailsClosed(t *testing.T) {
	id := uuid.New()
	old := hashPassword(t, "OldPass123")
	users := testutil.NewFakeUserRepo()
	users.Users[id] = &repo.User{ID: id, PasswordHash: &old}
	_, err := New(users).ChangePassword(context.Background(), id.String(), &ChangePasswordInput{OldPassword: "OldPass123", NewPassword: "NewPass456"})
	if !domainerr.IsCode(err, domainerr.CodeInternal) || *users.Users[id].PasswordHash != old {
		t.Fatalf("err=%v password=%v", err, users.Users[id].PasswordHash)
	}
}
