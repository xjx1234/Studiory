package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func newTestIssuer() *TokenIssuer {
	return NewTokenIssuer("test-secret-key-for-unit-tests", time.Hour, 24*time.Hour)
}

func tokenHeaderKID(t *testing.T, tokenStr string) (any, bool) {
	t.Helper()
	parser := jwt.NewParser()
	tok, _, err := parser.ParseUnverified(tokenStr, &Claims{})
	if err != nil {
		t.Fatalf("ParseUnverified failed: %v", err)
	}
	kid, ok := tok.Header["kid"]
	return kid, ok
}

func TestIssueTokenPair_ReturnsValidPair(t *testing.T) {
	issuer := newTestIssuer()

	pair, err := issuer.IssueTokenPair("user-1", "user", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}
	if pair.AccessToken == "" || pair.RefreshToken == "" {
		t.Fatal("expected non-empty access/refresh tokens")
	}
	if pair.AccessToken == pair.RefreshToken {
		t.Fatal("access and refresh tokens should differ")
	}
	if pair.ExpiresIn != int64(time.Hour.Seconds()) {
		t.Fatalf("ExpiresIn = %d, want %d", pair.ExpiresIn, int64(time.Hour.Seconds()))
	}
}

func TestTokenIssuer_TTLAccessors(t *testing.T) {
	issuer := NewTokenIssuer("secret", 30*time.Minute, 48*time.Hour)
	if issuer.AccessTokenTTL() != 30*time.Minute {
		t.Fatalf("AccessTokenTTL() = %v, want 30m", issuer.AccessTokenTTL())
	}
	if issuer.RefreshTokenTTL() != 48*time.Hour {
		t.Fatalf("RefreshTokenTTL() = %v, want 48h", issuer.RefreshTokenTTL())
	}
}

func TestParseAccessToken_ValidToken(t *testing.T) {
	issuer := newTestIssuer()
	pair, err := issuer.IssueTokenPair("user-1", "admin", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}

	claims, err := issuer.ParseAccessToken(pair.AccessToken)
	if err != nil {
		t.Fatalf("ParseAccessToken failed: %v", err)
	}
	if claims.UserID != "user-1" {
		t.Errorf("UserID = %q, want %q", claims.UserID, "user-1")
	}
	if claims.Role != "admin" {
		t.Errorf("Role = %q, want %q", claims.Role, "admin")
	}
	if claims.SessionID != "session-1" {
		t.Errorf("SessionID = %q, want %q", claims.SessionID, "session-1")
	}
}

func TestParseRefreshToken_ValidToken(t *testing.T) {
	issuer := newTestIssuer()
	pair, err := issuer.IssueTokenPair("user-1", "user", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}

	claims, err := issuer.ParseRefreshToken(pair.RefreshToken)
	if err != nil {
		t.Fatalf("ParseRefreshToken failed: %v", err)
	}
	if claims.UserID != "user-1" {
		t.Errorf("UserID = %q, want %q", claims.UserID, "user-1")
	}
}

func TestParseAccessToken_RejectsRefreshToken(t *testing.T) {
	issuer := newTestIssuer()
	pair, err := issuer.IssueTokenPair("user-1", "user", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}

	if _, err := issuer.ParseAccessToken(pair.RefreshToken); err == nil {
		t.Fatal("expected error when parsing refresh token as access token")
	}
}

func TestParseRefreshToken_RejectsAccessToken(t *testing.T) {
	issuer := newTestIssuer()
	pair, err := issuer.IssueTokenPair("user-1", "user", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}

	if _, err := issuer.ParseRefreshToken(pair.AccessToken); err == nil {
		t.Fatal("expected error when parsing access token as refresh token")
	}
}

func TestParseAccessToken_RejectsWrongSecret(t *testing.T) {
	issuer := newTestIssuer()
	other := NewTokenIssuer("a-completely-different-secret", time.Hour, time.Hour)

	pair, err := issuer.IssueTokenPair("user-1", "user", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}

	if _, err := other.ParseAccessToken(pair.AccessToken); err == nil {
		t.Fatal("expected error when parsing token signed with a different secret")
	}
}

func TestParseAccessToken_RejectsMalformedToken(t *testing.T) {
	issuer := newTestIssuer()

	cases := []string{"", "not-a-token", "a.b.c", "a.b.c.d"}
	for _, tokenStr := range cases {
		if _, err := issuer.ParseAccessToken(tokenStr); err == nil {
			t.Errorf("expected error for malformed token %q", tokenStr)
		}
	}
}

func TestParseAccessToken_RejectsExpiredToken(t *testing.T) {
	issuer := newTestIssuer()

	expired, err := signTokenWithKID("user-1", "user", "session-1", "access", -time.Hour, issuer.activeKID, issuer.keys[issuer.activeKID])
	if err != nil {
		t.Fatalf("signTokenWithKID failed: %v", err)
	}

	_, err = issuer.ParseAccessToken(expired)
	if err == nil {
		t.Fatal("expected error for expired token")
	}
	if !errors.Is(err, jwt.ErrTokenExpired) {
		t.Errorf("expected jwt.ErrTokenExpired, got: %v", err)
	}
}

// TestParseAccessToken_RejectsNoneAlgorithm 防止“alg=none”降级攻击：
// 即便攻击者构造了未签名 token，也必须被拒绝。
func TestParseAccessToken_RejectsNoneAlgorithm(t *testing.T) {
	issuer := newTestIssuer()

	claims := &Claims{
		UserID: "user-1",
		Role:   "admin",
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{"access"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	tokenStr, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("failed to build none-alg token: %v", err)
	}

	if _, err := issuer.ParseAccessToken(tokenStr); err == nil {
		t.Fatal("expected error for none-algorithm token")
	}
}

func TestIssueTokenPair_DifferentSessionsProduceDifferentTokens(t *testing.T) {
	issuer := newTestIssuer()

	pair1, err := issuer.IssueTokenPair("user-1", "user", "session-1")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}
	pair2, err := issuer.IssueTokenPair("user-1", "user", "session-2")
	if err != nil {
		t.Fatalf("IssueTokenPair failed: %v", err)
	}

	if pair1.AccessToken == pair2.AccessToken {
		t.Fatal("tokens for different sessions should differ")
	}

	claims1, err := issuer.ParseAccessToken(pair1.AccessToken)
	if err != nil {
		t.Fatalf("ParseAccessToken failed: %v", err)
	}
	claims2, err := issuer.ParseAccessToken(pair2.AccessToken)
	if err != nil {
		t.Fatalf("ParseAccessToken failed: %v", err)
	}
	if claims1.SessionID != "session-1" || claims2.SessionID != "session-2" {
		t.Fatalf("unexpected session ids: %q, %q", claims1.SessionID, claims2.SessionID)
	}
}

// TestIssueTokenPair_SameSecondTokensAreUnique 锁定「同一秒内签发的令牌必须互不相同」。
//
// 同用户、同角色、同会话的 payload 只有 sub/aud/iat/exp，而 jwt.NumericDate 默认按秒截断，
// HS256 又是确定性签名——缺少唯一 jti 时，同一秒内的两次签发会得到逐字节相同的令牌。
// 对刷新流程而言这是致命的：刷新会先把旧 refresh token 写进黑名单，再签一张「新」票，
// 结果新票就是刚被拉黑的那张，客户端下一次刷新直接被判重放并吊销整个会话。
func TestIssueTokenPair_SameSecondTokensAreUnique(t *testing.T) {
	issuer := newTestIssuer()

	const rounds = 50
	accessSeen := make(map[string]struct{}, rounds)
	refreshSeen := make(map[string]struct{}, rounds)
	jtiSeen := make(map[string]struct{}, rounds)

	for i := 0; i < rounds; i++ {
		pair, err := issuer.IssueTokenPair("user-1", "user", "session-1")
		if err != nil {
			t.Fatalf("IssueTokenPair #%d failed: %v", i, err)
		}
		if _, dup := accessSeen[pair.AccessToken]; dup {
			t.Fatalf("第 %d 次签发的 access token 与之前完全相同：缺少唯一 jti", i)
		}
		if _, dup := refreshSeen[pair.RefreshToken]; dup {
			t.Fatalf("第 %d 次签发的 refresh token 与之前完全相同：刷新会返回已被拉黑的票", i)
		}
		accessSeen[pair.AccessToken] = struct{}{}
		refreshSeen[pair.RefreshToken] = struct{}{}

		claims, err := issuer.ParseRefreshToken(pair.RefreshToken)
		if err != nil {
			t.Fatalf("ParseRefreshToken #%d failed: %v", i, err)
		}
		if claims.ID == "" {
			t.Fatalf("第 %d 次签发的 refresh token 缺少 jti（claims.ID）", i)
		}
		if _, dup := jtiSeen[claims.ID]; dup {
			t.Fatalf("第 %d 次签发的 jti 重复：%q", i, claims.ID)
		}
		jtiSeen[claims.ID] = struct{}{}
	}
}

func TestTokenIssuer_KIDRotationAndLegacyCompatibility(t *testing.T) {
	const (
		k1Secret = "key-1-secret-material-32-bytes!!"
		k2Secret = "key-2-secret-material-32-bytes!!"
		legacy   = "legacy-no-kid-secret-32-bytes!!!"
	)

	// 1. 第一代单密钥（无显式多密钥，且模拟轮换前的无 kid token）。
	issuerV1, err := NewTokenIssuerWithKeys("k1", map[string]string{"k1": k1Secret}, legacy, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatalf("NewTokenIssuerWithKeys v1: %v", err)
	}
	if issuerV1.ActiveKeyID() != "k1" {
		t.Fatalf("ActiveKeyID() = %q, want k1", issuerV1.ActiveKeyID())
	}
	pairV1, err := issuerV1.IssueTokenPair("u1", "user", "s1")
	if err != nil {
		t.Fatalf("IssueTokenPair v1: %v", err)
	}
	if kid, ok := tokenHeaderKID(t, pairV1.AccessToken); !ok || kid != "k1" {
		t.Fatalf("access header kid = %v (present=%v), want k1", kid, ok)
	}
	if kid, ok := tokenHeaderKID(t, pairV1.RefreshToken); !ok || kid != "k1" {
		t.Fatalf("refresh header kid = %v (present=%v), want k1", kid, ok)
	}

	// 构造历史无 kid 的 token（旧版本签发）。
	noKidTok := jwt.NewWithClaims(jwt.SigningMethodHS256, &Claims{
		UserID:    "legacy-user",
		Role:      "user",
		SessionID: "legacy-sess",
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        "jti-legacy",
			Subject:   "legacy-user",
			Audience:  jwt.ClaimStrings{"access"},
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	noKidStr, err := noKidTok.SignedString([]byte(legacy))
	if err != nil {
		t.Fatalf("sign legacy token: %v", err)
	}

	// 2. 轮换到 k2（同时保留 k1 与 legacy 用于平滑过渡）：新票写入 k2，旧 k1 与无 kid 均应通过验签。
	issuerV2, err := NewTokenIssuerWithKeys(
		"k2",
		map[string]string{"k1": k1Secret, "k2": k2Secret},
		legacy,
		time.Hour,
		24*time.Hour,
	)
	if err != nil {
		t.Fatalf("NewTokenIssuerWithKeys v2: %v", err)
	}
	pairV2, err := issuerV2.IssueTokenPair("u2", "admin", "s2")
	if err != nil {
		t.Fatalf("IssueTokenPair v2: %v", err)
	}
	if kid, ok := tokenHeaderKID(t, pairV2.AccessToken); !ok || kid != "k2" {
		t.Fatalf("v2 access header kid = %v, want k2", kid)
	}
	if _, err := issuerV2.ParseAccessToken(pairV2.AccessToken); err != nil {
		t.Fatalf("v2 should verify new k2 token: %v", err)
	}
	if _, err := issuerV2.ParseAccessToken(pairV1.AccessToken); err != nil {
		t.Fatalf("v2 should verify previous k1 token during rotation: %v", err)
	}
	if _, err := issuerV2.ParseRefreshToken(pairV1.RefreshToken); err != nil {
		t.Fatalf("v2 should verify previous k1 refresh token during rotation: %v", err)
	}
	if claims, err := issuerV2.ParseAccessToken(noKidStr); err != nil || claims.UserID != "legacy-user" {
		t.Fatalf("v2 should verify legacy no-kid token when legacySecret configured, got claims=%v err=%v", claims, err)
	}

	// 3. 未知 kid 或非法 kid header（即便用 active secret 签名）必须被拒绝；未配置 legacySecret 时无 kid token 也必须拒绝。
	issuerStrict, err := NewTokenIssuerWithKeys("k2", map[string]string{"k2": k2Secret}, "", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatalf("NewTokenIssuerWithKeys strict: %v", err)
	}
	if _, err := issuerStrict.ParseAccessToken(pairV1.AccessToken); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("retired kid k1 should fail with ErrUnknownKeyID, got %v", err)
	}
	if _, err := issuerStrict.ParseAccessToken(noKidStr); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("token without kid should fail when legacySecret is empty, got %v", err)
	}
	unknownKidTok := jwt.NewWithClaims(jwt.SigningMethodHS256, &Claims{
		UserID: "u",
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{"access"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	unknownKidTok.Header["kid"] = "k999"
	unknownKidStr, err := unknownKidTok.SignedString([]byte(k2Secret))
	if err != nil {
		t.Fatalf("sign unknownKidTok: %v", err)
	}
	if _, err := issuerStrict.ParseAccessToken(unknownKidStr); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("unknown kid must be rejected with ErrUnknownKeyID even if signed with active secret, got %v", err)
	}
}

func TestNewTokenIssuerWithKeys_RejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name      string
		activeKID string
		keys      map[string]string
	}{
		{"empty active kid", "", map[string]string{"k1": "s1"}},
		{"empty keys", "k1", map[string]string{}},
		{"nil keys", "k1", nil},
		{"active kid missing from keys", "k2", map[string]string{"k1": "s1"}},
		{"empty key id in map", "k1", map[string]string{"": "s1", "k1": "s1"}},
		{"empty secret in map", "k1", map[string]string{"k1": ""}},
		{"duplicate kid after trim", "k1", map[string]string{"k1": "s1", " k1 ": "s2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewTokenIssuerWithKeys(tc.activeKID, tc.keys, "", time.Hour, 24*time.Hour); !errors.Is(err, ErrInvalidKeySet) {
				t.Fatalf("expected ErrInvalidKeySet, got %v", err)
			}
		})
	}
}

func TestTokenIssuer_ExplicitDefaultRingDoesNotEnableLegacy(t *testing.T) {
	const key = "default-key-material-for-test-only"
	issuer, err := NewTokenIssuerWithKeys(DefaultKeyID, map[string]string{DefaultKeyID: key}, "", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := signTokenWithKID("user", "user", "session", "access", time.Hour, "", []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.ParseAccessToken(legacy); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("an explicit default-only ring must not accept a no-kid token: %v", err)
	}
	pair, err := issuer.IssueTokenPair("user", "user", "session")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.ParseAccessToken(pair.AccessToken); err != nil {
		t.Fatalf("current default kid token rejected: %v", err)
	}
}
