package authservice

import (
	"context"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/internal/testutil"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
)

const ttlTestSecret = "test-secret-key-for-unit-tests"

// tokenTestSvc 创建带 miniredis 的 AuthService 并预置一个活跃用户。
// 返回 service、预置用户和该用户的 refresh token。
func tokenTestSvc(t *testing.T) (*AuthServiceImpl, *repo.User, string) {
	t.Helper()
	_, rdb := newTestRDB(t)
	users := testutil.NewFakeUserRepo()

	issuer := testTokenIssuer()
	svc, ok := New(users, NewRedisCacheStore(rdb),
		WithTokenIssuer(issuer),
	).(*AuthServiceImpl)
	if !ok {
		t.Fatal("expected *AuthServiceImpl")
	}

	uid := uuid.New()
	phone := "13700000001"
	user := &repo.User{
		ID:       uid,
		Phone:    &phone,
		Nickname: "token-test-user",
		Role:     repo.RoleUser,
		Status:   repo.StatusActive,
	}
	users.Users[uid] = user

	pair, err := issuer.IssueTokenPair(uid.String(), repo.RoleUser, "sess-1")
	if err != nil {
		t.Fatalf("issue token pair: %v", err)
	}

	return svc, user, pair.RefreshToken
}

// TestRefresh_Success 验证合法 refresh token 能换取新 token pair。
func TestRefresh_Success(t *testing.T) {
	svc, user, refreshToken := tokenTestSvc(t)

	pair, e := svc.Refresh(context.Background(), refreshToken)
	if e != nil {
		t.Fatalf("refresh failed: %+v", e)
	}
	if pair == nil || pair.AccessToken == "" || pair.RefreshToken == "" {
		t.Fatal("expected non-empty token pair")
	}
	// 验证新 access token 可正常解析且携带正确的 userID
	claims, parseErr := svc.tokens.ParseAccessToken(pair.AccessToken)
	if parseErr != nil {
		t.Fatalf("parse new access token: %v", parseErr)
	}
	if claims.UserID != user.ID.String() {
		t.Errorf("new token userID = %q, want %q", claims.UserID, user.ID.String())
	}
}

// TestRefresh_RotatesRefreshToken 验证刷新确实换出了一张不同的 refresh token，
// 且这张新票能继续刷新下去。
//
// 缺少唯一 jti 时该链路是断的：新票与刚被写入黑名单的旧票逐字节相同，
// 客户端拿返回值再刷新会被判为重放（配置了会话存储时还会顺手吊销整个会话）。
func TestRefresh_RotatesRefreshToken(t *testing.T) {
	svc, _, refreshToken := tokenTestSvc(t)
	ctx := context.Background()

	seen := map[string]struct{}{refreshToken: {}}
	current := refreshToken
	const rounds = 5
	for i := 0; i < rounds; i++ {
		pair, e := svc.Refresh(ctx, current)
		if e != nil {
			t.Fatalf("第 %d 次刷新失败（新票不可用 = 轮换实际未生效）: %+v", i+1, e)
		}
		if _, dup := seen[pair.RefreshToken]; dup {
			t.Fatalf("第 %d 次刷新返回了已出现过的 refresh token：轮换未真正发生", i+1)
		}
		seen[pair.RefreshToken] = struct{}{}
		current = pair.RefreshToken
	}
}

// TestRefresh_RotationKeepsSessionAndReplayRevokes 在装配了会话存储的前提下固定完整链路：
// 连续轮换不得动 session（绝对过期，刷新不续期也不重建），而任一已消费的旧票被重放时，
// 必须吊销整族会话——包括刚刚换出的那张新票。
//
// 前一个用例（TestRefresh_RotatesRefreshToken）刻意不注入 session，只验证「票真的换了」；
// 会话链路本身需要 session.Store 才能覆盖，否则单设备/多设备的差异不会被任何用例盯住。
func TestRefresh_RotationKeepsSessionAndReplayRevokes(t *testing.T) {
	cases := []struct {
		name        string
		multiDevice bool
		phone       string
	}{
		{name: "multi-device", multiDevice: true, phone: "13800138041"},
		{name: "single-device", multiDevice: false, phone: "13800138042"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, sess, users := authWithSessions(t, tc.multiDevice)
			ctx := context.Background()
			uid := seedPasswordUser(t, users, tc.phone, "password")

			login, e := svc.Login(ctx, &auth.LoginRequest{
				GrantType: auth.GrantTypePassword, Phone: tc.phone, Password: "password",
			})
			if e != nil {
				t.Fatalf("login: %+v", e)
			}
			claims, err := testTokenIssuer().ParseAccessToken(login.Tokens.AccessToken)
			if err != nil {
				t.Fatalf("parse access token: %v", err)
			}
			if !sess.Validate(ctx, uid.String(), claims.SessionID) {
				t.Fatal("登录后会话应有效")
			}

			// 连续轮换：每轮新票都不同，且会话始终有效（刷新不续期也不重建 session）。
			var consumed []string
			current := login.Tokens.RefreshToken
			for i := 0; i < 3; i++ {
				pair, e := svc.Refresh(ctx, current)
				if e != nil {
					t.Fatalf("第 %d 次刷新失败: %+v", i+1, e)
				}
				if pair.RefreshToken == current {
					t.Fatalf("第 %d 次刷新没有换出新票", i+1)
				}
				if !sess.Validate(ctx, uid.String(), claims.SessionID) {
					t.Fatalf("第 %d 次刷新后会话被意外吊销：轮换不得影响 session", i+1)
				}
				consumed = append(consumed, current)
				current = pair.RefreshToken
			}

			// 重放最早那张已消费的票：拒绝本次刷新，并吊销整族会话。
			if _, e := svc.Refresh(ctx, consumed[0]); !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
				t.Fatalf("重放旧票 = %+v, want ErrInvalidToken", e)
			}
			if sess.Validate(ctx, uid.String(), claims.SessionID) {
				t.Fatal("重放必须吊销会话（否则攻击者与合法用户可继续用新票）")
			}
			// 会话吊销后，最新那张 refresh 也不能再换票。
			if _, e := svc.Refresh(ctx, current); !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
				t.Fatalf("吊销后最新票刷新 = %+v, want ErrInvalidToken", e)
			}
		})
	}
}

// TestRefresh_InvalidToken 验证无效 token 返回 ErrInvalidToken。
func TestRefresh_InvalidToken(t *testing.T) {
	svc, _, _ := tokenTestSvc(t)

	_, e := svc.Refresh(context.Background(), "not-a-valid-jwt")
	if !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %+v", e)
	}
}

// TestRefresh_DisabledUser 验证被禁用用户的 refresh 被拒绝。
func TestRefresh_DisabledUser(t *testing.T) {
	svc, user, refreshToken := tokenTestSvc(t)

	// 禁用用户
	user.Status = repo.StatusDisabled

	_, e := svc.Refresh(context.Background(), refreshToken)
	if !domainerr.IsCode(e, domainerr.CodeAccountDisabled) {
		t.Fatalf("expected ErrAccountDisabled, got %+v", e)
	}
}

// TestRefresh_NonUUIDUserIDRejected 是 fail-closed 回归：签名合法但 uid 声明不是
// UUID 的 refresh token 无法做禁用/存在性检查，必须直接拒绝，不能跳过检查继续签发。
func TestRefresh_NonUUIDUserIDRejected(t *testing.T) {
	_, rdb := newTestRDB(t)
	users := testutil.NewFakeUserRepo()
	issuer := testTokenIssuer()
	svc := New(users, NewRedisCacheStore(rdb), WithTokenIssuer(issuer)).(*AuthServiceImpl)

	pair, err := issuer.IssueTokenPair("not-a-uuid", repo.RoleUser, "sess-1")
	if err != nil {
		t.Fatalf("issue token pair: %v", err)
	}

	if _, e := svc.Refresh(context.Background(), pair.RefreshToken); !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %+v", e)
	}
}

// TestRefresh_ReplayRejected 验证同一 refresh token 二次刷新被 SetNX 拒绝。
func TestRefresh_ReplayRejected(t *testing.T) {
	svc, _, refreshToken := tokenTestSvc(t)

	// 第一次刷新成功
	pair1, e := svc.Refresh(context.Background(), refreshToken)
	if e != nil {
		t.Fatalf("first refresh failed: %+v", e)
	}
	if pair1 == nil {
		t.Fatal("expected token pair")
	}

	// 同一 token 再次刷新应被拒绝（SetNX 原子黑名单）
	_, e2 := svc.Refresh(context.Background(), refreshToken)
	if !domainerr.IsCode(e2, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken on replay, got %+v", e2)
	}
}

// TestRefresh_ReplayWithoutSessionStore 验证未注入会话存储（或 token 无 sid）时
// 重放仍被拒绝，但处置结果记为 no_session（没有可吊销的家族）。
func TestRefresh_ReplayWithoutSessionStore(t *testing.T) {
	_, rdb := newTestRDB(t)
	users := testutil.NewFakeUserRepo()
	issuer := testTokenIssuer()
	obs := &recordReplayObserver{}

	svc := New(users, NewRedisCacheStore(rdb),
		WithTokenIssuer(issuer),
		WithRefreshReplayObserver(obs),
	)

	uid := uuid.New()
	phone := "13700000009"
	users.Users[uid] = &repo.User{
		ID: uid, Phone: &phone, Nickname: "no-session-user",
		Role: repo.RoleUser, Status: repo.StatusActive,
	}
	pair, err := issuer.IssueTokenPair(uid.String(), repo.RoleUser, "sess-1")
	if err != nil {
		t.Fatalf("issue token pair: %v", err)
	}

	if _, e := svc.Refresh(context.Background(), pair.RefreshToken); e != nil {
		t.Fatalf("first refresh: %+v", e)
	}
	if _, e := svc.Refresh(context.Background(), pair.RefreshToken); !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected invalid token on replay, got %+v", e)
	}
	if len(obs.results) != 1 || obs.results[0] != "no_session" {
		t.Fatalf("replay results = %v, want [no_session]", obs.results)
	}
}

// TestLogout_Success 验证登出后该 refresh token 无法再刷新。
func TestLogout_Success(t *testing.T) {
	svc, _, refreshToken := tokenTestSvc(t)

	if e := svc.Logout(context.Background(), refreshToken); e != nil {
		t.Fatalf("logout failed: %+v", e)
	}

	// 登出后 refresh 应被拒绝
	_, e := svc.Refresh(context.Background(), refreshToken)
	if !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken after logout, got %+v", e)
	}
}

// TestLogout_EmptyToken 验证空 token 登出是无操作。
func TestLogout_EmptyToken(t *testing.T) {
	svc, _, _ := tokenTestSvc(t)

	if e := svc.Logout(context.Background(), ""); e != nil {
		t.Fatalf("logout with empty token should be no-op, got %+v", e)
	}
}

// TestRefresh_UserNotFound 验证用户已被删除后 refresh 被拒绝。
func TestRefresh_UserNotFound(t *testing.T) {
	svc, user, refreshToken := tokenTestSvc(t)

	// 从 repo 中删除用户（模拟用户被删除）
	delete(svc.users.(*testutil.FakeUserRepo).Users, user.ID)

	_, e := svc.Refresh(context.Background(), refreshToken)
	if !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for deleted user, got %+v", e)
	}
}

// TestRefresh_PreservesSessionID 验证刷新后的 token 携带原 sessionID（用于会话延续）。
func TestRefresh_PreservesSessionID(t *testing.T) {
	_, rdb := newTestRDB(t)
	users := testutil.NewFakeUserRepo()
	issuer := testTokenIssuer()

	svc, ok := New(users, NewRedisCacheStore(rdb),
		WithTokenIssuer(issuer),
	).(*AuthServiceImpl)
	if !ok {
		t.Fatal("expected *AuthServiceImpl")
	}

	uid := uuid.New()
	users.Users[uid] = &repo.User{
		ID:     uid,
		Role:   repo.RoleUser,
		Status: repo.StatusActive,
	}

	originalSessionID := "my-session-123"
	pair, err := issuer.IssueTokenPair(uid.String(), repo.RoleUser, originalSessionID)
	if err != nil {
		t.Fatalf("issue token pair: %v", err)
	}

	newPair, e := svc.Refresh(context.Background(), pair.RefreshToken)
	if e != nil {
		t.Fatalf("refresh failed: %+v", e)
	}

	// 解析新 refresh token，验证 sessionID 被保留
	claims, parseErr := issuer.ParseRefreshToken(newPair.RefreshToken)
	if parseErr != nil {
		t.Fatalf("parse new refresh token: %v", parseErr)
	}
	if claims.SessionID != originalSessionID {
		t.Errorf("sessionID = %q, want %q", claims.SessionID, originalSessionID)
	}
}

// ── 黑名单 TTL：跟随 token 自身寿命，而非硬编码 7 天 ────────────────────────────

// tokenSvcWithIssuers 装配「service 用 svcIssuer 校验、票由 tokenIssuer 签发」的组合。
// 两个签发器共用同一密钥才能互认——这正是「TTL 跟着票的 exp 走」与「跟着 jwt.refresh_ttl 走」
// 可以被区分开的原因。
func tokenSvcWithIssuers(t *testing.T, svcIssuer, tokenIssuer *auth.TokenIssuer) (*AuthServiceImpl, *miniredis.Miniredis, string) {
	t.Helper()
	mr, rdb := newTestRDB(t)
	users := testutil.NewFakeUserRepo()

	svc, ok := New(users, NewRedisCacheStore(rdb), WithTokenIssuer(svcIssuer)).(*AuthServiceImpl)
	if !ok {
		t.Fatal("expected *AuthServiceImpl")
	}

	uid := uuid.New()
	phone := "13700000009"
	users.Users[uid] = &repo.User{
		ID:       uid,
		Phone:    &phone,
		Nickname: "ttl-test-user",
		Role:     repo.RoleUser,
		Status:   repo.StatusActive,
	}

	pair, err := tokenIssuer.IssueTokenPair(uid.String(), repo.RoleUser, "sess-ttl")
	if err != nil {
		t.Fatalf("issue token pair: %v", err)
	}
	return svc, mr, pair.RefreshToken
}

// TestRefresh_BlacklistTTLFollowsTokenExpiry 验证刷新写入的黑名单 key 只保留到这张票自然过期。
// 配置里的 jwt.refresh_ttl 是 1 小时，但票本身只有 12 分钟——TTL 应该跟票，不跟配置，
// 更不是修复前那个硬编码的 7 天。
func TestRefresh_BlacklistTTLFollowsTokenExpiry(t *testing.T) {
	svc, mr, refreshToken := tokenSvcWithIssuers(t,
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, time.Hour),
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, 12*time.Minute),
	)

	if _, e := svc.Refresh(context.Background(), refreshToken); e != nil {
		t.Fatalf("refresh failed: %+v", e)
	}

	ttl := mr.TTL(svc.blacklistKey(refreshToken))
	switch {
	case ttl <= 0:
		t.Fatal("expected a positive blacklist TTL (miniredis 里 0 表示没设过期/永不回收)")
	case ttl > 12*time.Minute:
		t.Errorf("blacklist TTL = %v, want <= 票的剩余寿命 12m（修复前是硬编码 7 天）", ttl)
	case ttl < 10*time.Minute:
		t.Errorf("blacklist TTL = %v, 比票的实际寿命短太多，防重放窗口会提前失效", ttl)
	}
}

// TestRefresh_BlacklistTTLCappedByConfiguredRefreshTTL 验证异常长的票不会让黑名单超过配置上限。
func TestRefresh_BlacklistTTLCappedByConfiguredRefreshTTL(t *testing.T) {
	svc, mr, refreshToken := tokenSvcWithIssuers(t,
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, 5*time.Minute),
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, time.Hour),
	)

	if _, e := svc.Refresh(context.Background(), refreshToken); e != nil {
		t.Fatalf("refresh failed: %+v", e)
	}

	if ttl := mr.TTL(svc.blacklistKey(refreshToken)); ttl <= 0 || ttl > 5*time.Minute {
		t.Errorf("blacklist TTL = %v, want (0, 5m]（不得超过配置里的 jwt.refresh_ttl）", ttl)
	}
}

// TestRefresh_ExpiredTokenLeavesNoBlacklistKey 验证过期票被拒绝时不在 Redis 留下任何 key。
func TestRefresh_ExpiredTokenLeavesNoBlacklistKey(t *testing.T) {
	svc, mr, refreshToken := tokenSvcWithIssuers(t,
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, time.Hour),
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, -time.Minute), // 签发即过期
	)

	if _, e := svc.Refresh(context.Background(), refreshToken); !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for expired token, got %+v", e)
	}
	if keys := mr.Keys(); len(keys) != 0 {
		t.Errorf("expired refresh left %d redis keys: %v", len(keys), keys)
	}
}

// TestLogout_BlacklistTTLFollowsTokenExpiry 验证登出的黑名单 TTL 同样跟着票的剩余寿命。
func TestLogout_BlacklistTTLFollowsTokenExpiry(t *testing.T) {
	svc, mr, refreshToken := tokenSvcWithIssuers(t,
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, time.Hour),
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, 20*time.Minute),
	)

	if e := svc.Logout(context.Background(), refreshToken); e != nil {
		t.Fatalf("logout failed: %+v", e)
	}
	if ttl := mr.TTL(svc.blacklistKey(refreshToken)); ttl <= 0 || ttl > 20*time.Minute {
		t.Errorf("logout blacklist TTL = %v, want (0, 20m]", ttl)
	}
}

// TestLogout_UnparseableTokenWritesNoBlacklistKey 验证乱码 token 登出是幂等空操作。
// 修复前它照样会按 sha256(token) 写一个 7 天 TTL 的 key，等于给攻击者一个免费的 Redis 内存放大器。
func TestLogout_UnparseableTokenWritesNoBlacklistKey(t *testing.T) {
	svc, mr, _ := tokenSvcWithIssuers(t,
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, time.Hour),
		auth.NewTokenIssuer(ttlTestSecret, time.Hour, time.Hour),
	)
	before := len(mr.Keys())

	for _, junk := range []string{"not-a-jwt", "a.b.c", "random garbage"} {
		if e := svc.Logout(context.Background(), junk); e != nil {
			t.Fatalf("logout(%q) = %+v, want nil", junk, e)
		}
	}
	if after := len(mr.Keys()); after != before {
		t.Errorf("junk logout created %d redis keys (before=%d, after=%d)", after-before, before, after)
	}
}
