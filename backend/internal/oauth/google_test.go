package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGoogleProvider_Name(t *testing.T) {
	p := NewGoogleProvider(GoogleConfig{})
	if p.Name() != ProviderGoogle {
		t.Fatalf("Name() = %q, want %q", p.Name(), ProviderGoogle)
	}
}

func TestGoogleProvider_DefaultTokenInfoEndpoint(t *testing.T) {
	p := NewGoogleProvider(GoogleConfig{})
	if got := p.tokenInfoEndpoint(); got != googleTokenInfoURL {
		t.Fatalf("tokenInfoEndpoint() = %q, want %q", got, googleTokenInfoURL)
	}
}

func TestGoogleProvider_EmptyTokenReturnsInvalidToken(t *testing.T) {
	p := NewGoogleProvider(GoogleConfig{})
	_, err := p.Verify(context.Background(), VerifyRequest{})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestGoogleProvider_AccessTokenFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 没传 id_token 时应该改用 access_token 参数。
		if r.URL.Query().Get("access_token") != "at-good" || r.URL.Query().Get("id_token") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "sub-1", "aud": "test-client"})
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{ClientID: "test-client"})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	identity, err := p.Verify(context.Background(), VerifyRequest{AccessToken: "at-good"})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if identity.OpenID != "sub-1" {
		t.Fatalf("OpenID = %q, want sub-1", identity.OpenID)
	}
}

func TestGoogleProvider_NonOKStatusReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: "t"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestGoogleProvider_ErrorFieldInPayloadReturnsInvalidToken(t *testing.T) {
	const fakeToken = "synthetic-google-credential"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":             "upstream_error_" + fakeToken,
			"error_description": "rejected " + fakeToken,
		})
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: fakeToken})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
	if strings.Contains(err.Error(), fakeToken) {
		t.Fatal("provider error contains reflected upstream text")
	}
}

func TestGoogleProvider_MissingSubReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"aud": "any"})
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: "t"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestGoogleProvider_MalformedJSONReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: "t"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestGoogleProvider_NoClientIDReturnsNotConfigured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "sub-1", "aud": "whatever"})
	}))
	defer srv.Close()

	// ClientID 未配置：必须拒绝，不能跳过 aud 校验。
	p := NewGoogleProvider(GoogleConfig{})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: "t"})
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}
}

func TestGoogleProvider_MissingAudReturnsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "sub-1"}) // 无 aud 字段
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{ClientID: "test-client"})
	p.tokenInfoURL = srv.URL
	p.client = srv.Client()

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: "t"})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for missing aud, got %v", err)
	}
}

func TestGoogleProvider_TransportErrorPropagates(t *testing.T) {
	p := NewGoogleProvider(GoogleConfig{})
	p.tokenInfoURL = "http://127.0.0.1:1/unreachable" // 立即拒绝连接的端口
	p.client = &http.Client{Timeout: 2 * time.Second}

	const secretToken = "google-secret-id-token-xyz"
	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: secretToken})
	if err == nil {
		t.Fatal("expected a transport error")
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("expected *url.Error preserved, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(urlErr.URL, "id_token=") {
		t.Fatalf("transport error leaked id_token: err=%q url=%q", err.Error(), urlErr.URL)
	}
}

func TestGoogleProvider_CanceledContextPreservesErrorChainWithoutToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{ClientID: "test-client"}, WithHTTPTransport(srv.Client().Transport))
	p.tokenInfoURL = srv.URL

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	const secretToken = "google-secret-access-token-abc"
	_, err := p.Verify(ctx, VerifyRequest{AccessToken: secretToken})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled in error chain, got %v", err)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("canceled error leaked access_token: %q", err.Error())
	}
}

func TestGoogleProvider_UnparseableRedirectLocationDoesNotLeakToken(t *testing.T) {
	// 复现：模拟上游返回 302 且携带无法解析的 Location（含假凭据），
	// stdlib http.Client 会把原始 Location 拼进底层错误文本；Provider 返回前必须彻底清除。
	const fakeToken = "fake-google-id-token-redirect-leak"
	// 使用含控制字符/非法转义的 Location 让 stdlib client 必定走 failed to parse Location header 分支。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://127.0.0.1/%zz?id_token="+fakeToken)
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	p := NewGoogleProvider(GoogleConfig{ClientID: "test-client"}, WithHTTPTransport(srv.Client().Transport))
	p.tokenInfoURL = srv.URL

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: fakeToken})
	if err == nil {
		t.Fatal("expected error for unparseable Location header")
	}
	if strings.Contains(err.Error(), fakeToken) || strings.Contains(err.Error(), "%zz") {
		t.Fatalf("google redirect error leaked credential/location: %q", err.Error())
	}
}
