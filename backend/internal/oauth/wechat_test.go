package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWechatProvider_Name(t *testing.T) {
	p := NewWechatProvider(WechatConfig{})
	if p.Name() != ProviderWechat {
		t.Fatalf("Name() = %q, want %q", p.Name(), ProviderWechat)
	}
}

func TestWechatProvider_DefaultUserInfoEndpoint(t *testing.T) {
	p := NewWechatProvider(WechatConfig{})
	if got := p.userInfoEndpoint(); got != wechatUserInfoURL {
		t.Fatalf("userInfoEndpoint() = %q, want %q", got, wechatUserInfoURL)
	}
}

func TestWechatProvider_MissingAccessTokenOrOpenIDReturnsInvalidToken(t *testing.T) {
	p := NewWechatProvider(WechatConfig{})

	cases := []VerifyRequest{
		{},
		{AccessToken: "only-token"},
		{OpenID: "only-openid"},
	}
	for _, req := range cases {
		if _, err := p.Verify(context.Background(), req); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("req=%+v: expected ErrInvalidToken, got %v", req, err)
		}
	}
}

func TestWechatProvider_NonOKStatusCannotVerifyIdentity(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			const openID = "matching-openid"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect" {
					// 即使重定向目标返回匹配身份，也不能把 302 当成功。
					_ = json.NewEncoder(w).Encode(map[string]any{"openid": openID})
					return
				}
				if status == http.StatusFound {
					w.Header().Set("Location", "/redirect")
				}
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"openid": openID})
			}))
			defer srv.Close()

			p := NewWechatProvider(WechatConfig{})
			p.userInfoURL = srv.URL
			identity, err := p.Verify(context.Background(), VerifyRequest{AccessToken: "test-token", OpenID: openID})
			if identity != nil || !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("status %d: expected nil identity and ErrInvalidToken, got identity=%+v err=%v", status, identity, err)
			}
		})
	}
}

func TestWechatProvider_ErrCodeReturnsInvalidToken(t *testing.T) {
	const fakeToken = "synthetic-wechat-credential"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 40001, "errmsg": "rejected " + fakeToken})
	}))
	defer srv.Close()

	p := NewWechatProvider(WechatConfig{})
	p.userInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{AccessToken: fakeToken, OpenID: "o"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
	if strings.Contains(err.Error(), fakeToken) || !strings.Contains(err.Error(), "40001") {
		t.Fatal("expected only the upstream code, not the reflected error text")
	}
}

func TestWechatProvider_OpenIDMismatchReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 返回的 openid 与请求方传入的不一致（可能是伪造的 access_token 配不同 openid）。
		_ = json.NewEncoder(w).Encode(map[string]any{"openid": "someone-else"})
	}))
	defer srv.Close()

	p := NewWechatProvider(WechatConfig{})
	p.userInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{AccessToken: "t", OpenID: "expected-openid"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestWechatProvider_EmptyOpenIDInResponseReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"openid": ""})
	}))
	defer srv.Close()

	p := NewWechatProvider(WechatConfig{})
	p.userInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{AccessToken: "t", OpenID: "expected-openid"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestWechatProvider_MalformedJSONReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()

	p := NewWechatProvider(WechatConfig{})
	p.userInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{AccessToken: "t", OpenID: "o"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestWechatProvider_TransportErrorSanitizesToken(t *testing.T) {
	p := NewWechatProvider(WechatConfig{})
	p.userInfoURL = "http://127.0.0.1:1/sns/userinfo"
	p.client = &http.Client{Timeout: 2 * time.Second}

	const secretToken = "wechat-secret-access-token-999"
	_, err := p.Verify(context.Background(), VerifyRequest{
		AccessToken: secretToken,
		OpenID:      "wx-openid-1",
	})
	if err == nil {
		t.Fatal("expected transport error")
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("expected *url.Error preserved, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(urlErr.URL, "access_token=") {
		t.Fatalf("transport error leaked access_token: err=%q url=%q", err.Error(), urlErr.URL)
	}
}
