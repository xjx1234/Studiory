package authservice

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/oauth"
	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/internal/testutil"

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
