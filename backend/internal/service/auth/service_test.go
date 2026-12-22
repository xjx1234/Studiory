package authservice

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/oauth"
	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/internal/testutil"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func testTokenIssuer() *auth.TokenIssuer {
	return auth.NewTokenIssuer("test-secret-key-for-unit-tests", time.Hour, time.Hour)
}

// fakeOAuthRepo 是 OAuth repo 的内存实现，仅用于 auth service 测试。
type fakeOAuthRepo struct {
	byKey map[string]*repo.User
}

func newFakeOAuthRepo() *fakeOAuthRepo {
	return &fakeOAuthRepo{byKey: make(map[string]*repo.User)}
}

func oauthKey(provider, openID string) string {
	return provider + ":" + openID
}

func (r *fakeOAuthRepo) GetOAuth(_ context.Context, provider, openID string) (*repo.UserOAuth, error) {
	return nil, repo.ErrNotFound
}

func (r *fakeOAuthRepo) CreateOAuth(_ context.Context, userID uuid.UUID, provider, openID string) (*repo.UserOAuth, error) {
	key := oauthKey(provider, openID)
	if _, exists := r.byKey[key]; exists {
		return nil, errors.New("oauth binding already exists")
	}
	return &repo.UserOAuth{
		ID:       uuid.New(),
		UserID:   userID,
		Provider: provider,
		OpenID:   openID,
	}, nil
}

func (r *fakeOAuthRepo) GetUserByOAuth(_ context.Context, provider, openID string) (*repo.User, error) {
	if u, ok := r.byKey[oauthKey(provider, openID)]; ok {
		return u, nil
	}
	return nil, repo.ErrNotFound
}

func (r *fakeOAuthRepo) bind(user *repo.User, provider, openID string) {
	r.byKey[oauthKey(provider, openID)] = user
}

func TestLoginWithOAuthCreatesUserOnFirstLogin(t *testing.T) {
	users := testutil.NewFakeUserRepo()
	oauthRepo := newFakeOAuthRepo()

	svc := New(users, nil,
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(oauthRepo),
		WithOAuthDevMode(true),
	)

	result, e := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType: auth.GrantTypeOAuth,
		Provider:  "wechat",
		OpenID:    "wx_openid_001",
	})
	if e != nil {
		t.Fatalf("login failed: %+v", e)
	}
	if result == nil || result.Tokens == nil || result.User == nil {
		t.Fatal("expected login result with tokens and user")
	}
	if len(users.Created) != 1 {
		t.Fatalf("expected 1 created user, got %d", len(users.Created))
	}

	// 绑定后再次登录应直接返回同一用户
	oauthRepo.bind(users.Created[0], "wechat", "wx_openid_001")

	result2, e2 := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType: auth.GrantTypeOAuth,
		Provider:  "wechat",
		OpenID:    "wx_openid_001",
	})
	if e2 != nil {
		t.Fatalf("second login failed: %+v", e2)
	}
	if result2.User.ID != result.User.ID {
		t.Fatalf("expected same user id, got %s vs %s", result2.User.ID, result.User.ID)
	}
}

func TestLoginWithOAuthRejectsUnknownProvider(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo(), nil,
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(newFakeOAuthRepo()),
		WithOAuthDevMode(true),
	)

	_, e := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType: auth.GrantTypeOAuth,
		Provider:  "unknown",
		OpenID:    "id_001",
	})
	if e == nil {
		t.Fatal("expected unsupported grant error")
	}
}

func TestLoginWithOAuthRequiresVerifierOrDevMode(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo(), nil,
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(newFakeOAuthRepo()),
		WithOAuthDevMode(false),
	)

	_, e := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType: auth.GrantTypeOAuth,
		Provider:  "wechat",
		OpenID:    "wx_openid_001",
	})
	if e == nil {
		t.Fatal("expected unsupported grant when dev mode disabled and no verifier")
	}
}

type stubOAuthVerifier struct {
	identity *oauth.Identity
	err      error
}

func (s *stubOAuthVerifier) Verify(_ context.Context, _ oauth.VerifyRequest) (*oauth.Identity, error) {
	return s.identity, s.err
}

func TestLoginWithOAuthVerifiesTokenInProduction(t *testing.T) {
	users := testutil.NewFakeUserRepo()
	oauthRepo := newFakeOAuthRepo()

	svc := New(users, nil,
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(oauthRepo),
		WithOAuthDevMode(false),
		WithOAuthVerifier(&stubOAuthVerifier{
			identity: &oauth.Identity{OpenID: "verified-openid", Nickname: "OAuth用户"},
		}),
	)

	result, e := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType:   auth.GrantTypeOAuth,
		Provider:    "google",
		AccessToken: "third-party-token",
	})
	if e != nil {
		t.Fatalf("login failed: %+v", e)
	}
	if result.User.Nickname != "OAuth用户" {
		t.Fatalf("nickname = %q", result.User.Nickname)
	}
	if len(users.Created) != 1 {
		t.Fatalf("expected 1 created user, got %d", len(users.Created))
	}
}

func TestLoginWithOAuthInvalidToken(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo(), nil,
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(newFakeOAuthRepo()),
		WithOAuthVerifier(&stubOAuthVerifier{err: oauth.ErrInvalidToken}),
	)

	_, e := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType: auth.GrantTypeOAuth,
		Provider:  "google",
		IDToken:   "bad-token",
	})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %+v", e)
	}
}

func TestLoginWithOAuthTransportErrorLogsDoNotLeakToken(t *testing.T) {
	// 通过真实 WechatProvider + Router 触发外呼失败，验证 service LogInternal 落盘的 error 不含 access_token。
	const secretToken = "wechat-secret-access-token-leak-check"

	provider := oauth.NewWechatProvider(
		oauth.WechatConfig{AppID: "wx-app"},
		oauth.WithHTTPTransport(http.DefaultTransport),
	)
	// 用已过期上下文强制触发 http.Client.Do 返回 *url.Error，无需绑定本地端口。
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	core, logs := observer.New(zap.ErrorLevel)
	svc := New(testutil.NewFakeUserRepo(), nil,
		WithLogger(zap.New(core)),
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(newFakeOAuthRepo()),
		WithOAuthProviders([]string{oauth.ProviderWechat}),
		WithOAuthVerifier(oauth.NewRouter(zap.NewNop(), false, provider)),
	)

	_, e := svc.Login(ctx, &auth.LoginRequest{
		GrantType:   auth.GrantTypeOAuth,
		Provider:    oauth.ProviderWechat,
		AccessToken: secretToken,
		OpenID:      "wx_openid_leak_test",
	})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected CodeInternal on transport failure, got %+v", e)
	}
	if logs.Len() == 0 {
		t.Fatal("expected internal error log entry")
	}
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, secretToken) {
			t.Fatalf("log message leaked access_token: %q", entry.Message)
		}
		for _, field := range entry.Context {
			if strings.Contains(field.String, secretToken) {
				t.Fatalf("log field %s leaked access_token: %q", field.Key, field.String)
			}
			if errVal, ok := field.Interface.(error); ok && errVal != nil && strings.Contains(errVal.Error(), secretToken) {
				t.Fatalf("log error field %s leaked access_token: %q", field.Key, errVal.Error())
			}
		}
	}
}

func TestLoginWithOAuthRedirectLocationErrorLogsDoNotLeakToken(t *testing.T) {
	// 复现：上游返回不可解析的 Location 头且含假凭据时，auth service LogInternal 不得记录凭据原文。
	const fakeToken = "fake-wechat-access-token-location-leak"
	locLeakProvider := oauth.NewWechatProvider(
		oauth.WechatConfig{AppID: "wx-app"},
		oauth.WithHTTPTransport(rtFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://127.0.0.1/%zz?access_token=" + fakeToken}},
				Body:       http.NoBody,
			}, nil
		})),
	)

	core, logs := observer.New(zap.ErrorLevel)
	svc := New(testutil.NewFakeUserRepo(), nil,
		WithLogger(zap.New(core)),
		WithTokenIssuer(testTokenIssuer()),
		WithOAuthRepo(newFakeOAuthRepo()),
		WithOAuthProviders([]string{oauth.ProviderWechat}),
		WithOAuthVerifier(oauth.NewRouter(zap.NewNop(), false, locLeakProvider)),
	)

	_, e := svc.Login(context.Background(), &auth.LoginRequest{
		GrantType:   auth.GrantTypeOAuth,
		Provider:    oauth.ProviderWechat,
		AccessToken: fakeToken,
		OpenID:      "wx_openid_redirect_leak",
	})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected CodeInternal on unparseable redirect, got %+v", e)
	}
	if logs.Len() == 0 {
		t.Fatal("expected internal error log entry")
	}
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, fakeToken) {
			t.Fatalf("log message leaked token: %q", entry.Message)
		}
		for _, field := range entry.Context {
			if strings.Contains(field.String, fakeToken) {
				t.Fatalf("log field %s leaked token: %q", field.Key, field.String)
			}
			if errVal, ok := field.Interface.(error); ok && errVal != nil && strings.Contains(errVal.Error(), fakeToken) {
				t.Fatalf("log error field %s leaked token: %q", field.Key, errVal.Error())
			}
		}
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestLoginWithOAuthAppleJWKSFailureReturnsInternal(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	signToken := func(kid string) string {
		now := time.Now()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": "https://appleid.apple.com",
			"aud": "apple-client-1",
			"sub": "apple-sub-1",
			"iat": now.Unix(),
			"exp": now.Add(time.Hour).Unix(),
		})
		tok.Header["kid"] = kid
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Fatalf("sign token: %v", err)
		}
		return signed
	}
	idToken := signToken("kid-1")

	const upstreamBodySecret = "apple-jwks-upstream-body-secret"
	jwks := func(keys ...map[string]string) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"keys": keys, "detail": upstreamBodySecret})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	validKey := map[string]string{
		"kty": "RSA", "kid": "other", "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"non-200 jwks", http.StatusServiceUnavailable, upstreamBodySecret},
		{"missing modulus", http.StatusOK, jwks(map[string]string{"kty": "RSA", "kid": "kid-1", "e": "AQAB"})},
		{"malformed target among usable keys", http.StatusOK, jwks(validKey, map[string]string{
			"kty": "RSA", "kid": "kid-1", "n": upstreamBodySecret + "!", "e": "AQAB",
		})},
	} {
		t.Run(tc.name+" returns CodeInternal and logs without body leak", func(t *testing.T) {
			provider := oauth.NewAppleProvider(
				oauth.AppleConfig{ClientID: "apple-client-1"},
				oauth.WithHTTPTransport(rtFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.status,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})),
			)

			core, logs := observer.New(zap.ErrorLevel)
			svc := New(testutil.NewFakeUserRepo(), nil,
				WithLogger(zap.New(core)),
				WithTokenIssuer(testTokenIssuer()),
				WithOAuthRepo(newFakeOAuthRepo()),
				WithOAuthProviders([]string{oauth.ProviderApple}),
				WithOAuthVerifier(oauth.NewRouter(zap.NewNop(), false, provider)),
			)

			_, e := svc.Login(context.Background(), &auth.LoginRequest{
				GrantType: auth.GrantTypeOAuth,
				Provider:  oauth.ProviderApple,
				IDToken:   idToken,
			})
			if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
				t.Fatalf("expected CodeInternal on Apple JWKS failure, got %+v", e)
			}
			if logs.Len() == 0 {
				t.Fatal("expected internal error log entry")
			}
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, upstreamBodySecret) {
					t.Fatalf("log message leaked body: %q", entry.Message)
				}
				for _, field := range entry.Context {
					if strings.Contains(field.String, upstreamBodySecret) {
						t.Fatalf("log field %s leaked body: %q", field.Key, field.String)
					}
					if errVal, ok := field.Interface.(error); ok && errVal != nil && strings.Contains(errVal.Error(), upstreamBodySecret) {
						t.Fatalf("log error field %s leaked body: %q", field.Key, errVal.Error())
					}
				}
			}
		})
	}

	t.Run("unknown kid after valid jwks still returns CodeInvalidToken", func(t *testing.T) {
		jwksPayload := jwks(validKey)
		provider := oauth.NewAppleProvider(
			oauth.AppleConfig{ClientID: "apple-client-1"},
			oauth.WithHTTPTransport(rtFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(jwksPayload)),
				}, nil
			})),
		)

		core, logs := observer.New(zap.ErrorLevel)
		svc := New(testutil.NewFakeUserRepo(), nil,
			WithLogger(zap.New(core)),
			WithTokenIssuer(testTokenIssuer()),
			WithOAuthRepo(newFakeOAuthRepo()),
			WithOAuthProviders([]string{oauth.ProviderApple}),
			WithOAuthVerifier(oauth.NewRouter(zap.NewNop(), false, provider)),
		)

		_, e := svc.Login(context.Background(), &auth.LoginRequest{
			GrantType: auth.GrantTypeOAuth,
			Provider:  oauth.ProviderApple,
			IDToken:   signToken("unknown-kid"),
		})
		if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidToken) {
			t.Fatalf("expected CodeInvalidToken for unknown kid, got %+v", e)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected no internal error log for invalid token, got %d", logs.Len())
		}
	})
}
