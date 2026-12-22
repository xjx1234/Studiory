package oauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const testAppleKid = "test-kid-1"

func generateTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return key
}

func base64URLBigInt(n *big.Int) string {
	return base64.RawURLEncoding.EncodeToString(n.Bytes())
}

func base64URLExponent(e int) string {
	buf := big.NewInt(int64(e)).Bytes()
	return base64.RawURLEncoding.EncodeToString(buf)
}

func newAppleJWKSServer(t *testing.T, pub *rsa.PublicKey, kid string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"keys": []map[string]string{
				{
					"kty": "RSA",
					"kid": kid,
					"use": "sig",
					"alg": "RS256",
					"n":   base64URLBigInt(pub.N),
					"e":   base64URLExponent(pub.E),
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func signAppleTestToken(t *testing.T, key *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signed
}

func defaultAppleClaims(aud, sub string) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss":   "https://appleid.apple.com",
		"aud":   aud,
		"sub":   sub,
		"email": "user@example.com",
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	}
}

func TestAppleProvider_Name(t *testing.T) {
	p := NewAppleProvider(AppleConfig{})
	if p.Name() != ProviderApple {
		t.Fatalf("Name() = %q, want %q", p.Name(), ProviderApple)
	}
}

func TestAppleProvider_DefaultJWKSEndpoint(t *testing.T) {
	p := NewAppleProvider(AppleConfig{})
	if got := p.jwksEndpoint(); got != appleJWKSURL {
		t.Fatalf("jwksEndpoint() = %q, want %q", got, appleJWKSURL)
	}
}

func TestAppleProvider_MissingIDTokenReturnsInvalidToken(t *testing.T) {
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	_, err := p.Verify(context.Background(), VerifyRequest{})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_VerifySuccess(t *testing.T) {
	key := generateTestRSAKey(t)
	srv := newAppleJWKSServer(t, &key.PublicKey, testAppleKid)
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "apple-sub-1"))

	identity, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if identity.OpenID != "apple-sub-1" || identity.Email != "user@example.com" {
		t.Fatalf("unexpected identity: %+v", identity)
	}
}

func TestAppleProvider_CachesJWKSAcrossCalls(t *testing.T) {
	key := generateTestRSAKey(t)
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		resp := map[string]any{
			"keys": []map[string]string{
				{
					"kty": "RSA", "kid": testAppleKid, "use": "sig", "alg": "RS256",
					"n": base64URLBigInt(key.N), "e": base64URLExponent(key.E),
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	for i := 0; i < 3; i++ {
		tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "apple-sub-1"))
		if _, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr}); err != nil {
			t.Fatalf("Verify #%d: %v", i, err)
		}
	}
	if hits != 1 {
		t.Errorf("expected JWKS to be fetched once and cached, got %d fetches", hits)
	}
}

func TestAppleProvider_AudMismatchReturnsInvalidToken(t *testing.T) {
	key := generateTestRSAKey(t)
	srv := newAppleJWKSServer(t, &key.PublicKey, testAppleKid)
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "expected-client"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("other-client", "apple-sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_MissingSubReturnsInvalidToken(t *testing.T) {
	key := generateTestRSAKey(t)
	srv := newAppleJWKSServer(t, &key.PublicKey, testAppleKid)
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	claims := defaultAppleClaims("client-1", "")
	delete(claims, "sub")
	tokenStr := signAppleTestToken(t, key, testAppleKid, claims)

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_UnexpectedSigningMethodRejected(t *testing.T) {
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})

	// HS256 而非 RS256：Apple 只用 RS256 签发，收到别的算法应直接拒绝，不去尝试联网校验。
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, defaultAppleClaims("client-1", "sub-1"))
	tokenStr, err := token.SignedString([]byte("some-secret"))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	_, err = p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_MissingKidRejected(t *testing.T) {
	key := generateTestRSAKey(t)
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, defaultAppleClaims("client-1", "sub-1"))
	// 不设置 kid header。
	tokenStr, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	_, err = p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_UnknownKidRejected(t *testing.T) {
	key := generateTestRSAKey(t)
	srv := newAppleJWKSServer(t, &key.PublicKey, testAppleKid)
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, key, "some-other-kid", defaultAppleClaims("client-1", "sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_UnknownKidThrottledAfterRefresh(t *testing.T) {
	key := generateTestRSAKey(t)
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		resp := map[string]any{
			"keys": []map[string]string{
				{
					"kty": "RSA", "kid": testAppleKid, "use": "sig", "alg": "RS256",
					"n": base64URLBigInt(key.N), "e": base64URLExponent(key.E),
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	// 首次合法登录触发一次成功刷新
	validToken := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))
	if _, err := p.Verify(context.Background(), VerifyRequest{IDToken: validToken}); err != nil {
		t.Fatalf("Verify valid token: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 JWKS fetch after first verify, got %d", hits)
	}

	// 最小刷新间隔内，伪造随机 kid 的 token 不得再触发远程请求
	for i := 0; i < 5; i++ {
		forged := signAppleTestToken(t, key, fmt.Sprintf("forged-kid-%d", i), defaultAppleClaims("client-1", "sub-1"))
		if _, err := p.Verify(context.Background(), VerifyRequest{IDToken: forged}); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("forged kid #%d: expected ErrInvalidToken, got %v", i, err)
		}
	}
	if hits != 1 {
		t.Errorf("expected JWKS fetch throttled to 1, got %d fetches", hits)
	}
}

func TestAppleProvider_JWKSFetchFailureRejected(t *testing.T) {
	const upstreamBodySecret = "upstream-internal-error-body"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(upstreamBodySecret))
	}))
	defer srv.Close()

	key := generateTestRSAKey(t)
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if err == nil {
		t.Fatal("expected upstream error when JWKS returns 500")
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Fatalf("JWKS HTTP 500 must not be classified as ErrInvalidToken, got %v", err)
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("expected status 500 in error, got %v", err)
	}
	if strings.Contains(err.Error(), upstreamBodySecret) {
		t.Fatalf("JWKS error leaked upstream body: %q", err.Error())
	}
}

func TestAppleProvider_MalformedJWKSRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json secret-body"))
	}))
	defer srv.Close()

	key := generateTestRSAKey(t)
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if err == nil {
		t.Fatal("expected error for malformed JWKS")
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Fatalf("malformed JWKS must not be classified as ErrInvalidToken, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-body") {
		t.Fatalf("malformed JWKS error leaked body: %q", err.Error())
	}
}

func TestAppleProvider_NoUsableKeysRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// kty 不是 RSA，refreshJWKS 会跳过它，最终 keys 为空。
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{"kty": "EC", "kid": testAppleKid}},
		})
	}))
	defer srv.Close()

	key := generateTestRSAKey(t)
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if err == nil {
		t.Fatal("expected error when JWKS has no usable RSA keys")
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Fatalf("empty JWKS must not be classified as ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_WrongSigningKeyRejected(t *testing.T) {
	signingKey := generateTestRSAKey(t)
	otherKey := generateTestRSAKey(t)
	// JWKS 里发布的是另一把 key，和签名用的 key 不匹配 —— 验签必须失败。
	srv := newAppleJWKSServer(t, &otherKey.PublicKey, testAppleKid)
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	tokenStr := signAppleTestToken(t, signingKey, testAppleKid, defaultAppleClaims("client-1", "sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_TransportErrorSanitizesURL(t *testing.T) {
	key := generateTestRSAKey(t)
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = "http://user:apple-secret-pw@127.0.0.1:1/auth/keys?secret_q=apple-secret-qs"
	p.client = &http.Client{Timeout: 2 * time.Second}

	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))

	_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
	if err == nil {
		t.Fatal("expected error when jwks endpoint is unreachable")
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Fatalf("JWKS transport error must not be classified as ErrInvalidToken, got %v", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("expected *url.Error preserved, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), "apple-secret-pw") || strings.Contains(err.Error(), "apple-secret-qs") ||
		strings.Contains(urlErr.URL, "apple-secret-pw") || strings.Contains(urlErr.URL, "apple-secret-qs") {
		t.Fatalf("apple error leaked url secret: err=%q url=%q", err.Error(), urlErr.URL)
	}
}

type appleRTFunc func(*http.Request) (*http.Response, error)

func (f appleRTFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestAppleProvider_InvalidKeyDoesNotPoisonCache(t *testing.T) {
	key := generateTestRSAKey(t)
	n, e := base64URLBigInt(key.N), base64URLExponent(key.E)
	req := VerifyRequest{IDToken: signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))}
	for _, tc := range []struct{ name, n, e string }{
		{"missing modulus", "", e},
		{"missing exponent", n, ""},
		{"zero modulus", "AA", e},
		{"short modulus", "Aw", e},
		{"zero exponent", n, "AA"},
		{"even exponent", n, "BA"},
		{"oversized exponent", n, "AQAAAAE"},
		{"invalid encoding", "secret-body!", e},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			p := NewAppleProvider(AppleConfig{ClientID: "client-1"}, WithHTTPTransport(appleRTFunc(func(*http.Request) (*http.Response, error) {
				calls++
				mod, exp := n, e
				if calls == 1 {
					mod, exp = tc.n, tc.e
				}
				body := fmt.Sprintf(`{"keys":[{"kty":"RSA","kid":%q,"n":%q,"e":%q}]}`, testAppleKid, mod, exp)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})))
			if _, err := p.Verify(context.Background(), req); err == nil || errors.Is(err, ErrInvalidToken) || strings.Contains(err.Error(), "secret-body") {
				t.Fatalf("expected sanitized upstream failure, got %v", err)
			}
			if len(p.jwks) != 0 || !p.lastRefresh.IsZero() {
				t.Fatal("invalid key was cached as a successful refresh")
			}
			if _, err := p.Verify(context.Background(), req); err != nil || calls != 2 {
				t.Fatalf("expected immediate recovery, calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestAppleProvider_PartialJWKSClassifiesEachKID(t *testing.T) {
	key := generateTestRSAKey(t)
	valid := func(kid string) string {
		return fmt.Sprintf(`{"kty":"RSA","kid":%q,"n":%q,"e":%q}`, kid, base64URLBigInt(key.N), base64URLExponent(key.E))
	}
	partial := valid("good") + `,{"kty":"RSA","kid":"broken","n":"secret-body!","e":"AQAB"}`
	body := partial
	calls := 0
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"}, WithHTTPTransport(appleRTFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"keys":[` + body + `]}`))}, nil
	})))
	verify := func(kid string) error {
		token := signAppleTestToken(t, key, kid, defaultAppleClaims("client-1", "sub-1"))
		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: token})
		return err
	}
	previous := time.Now().Add(-2 * jwksRefreshMinInterval)
	p.lastRefresh = previous
	p.jwks["old"] = &key.PublicKey
	if err := verify("good"); err != nil {
		t.Fatalf("unrelated broken key must not reject a valid key: %v", err)
	}
	if err := verify("absent"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("unknown kid should still be invalid: %v", err)
	}
	if err := verify("broken"); err == nil || errors.Is(err, ErrInvalidToken) || strings.Contains(err.Error(), "secret-body") {
		t.Fatalf("expected sanitized upstream failure for malformed target, got %v", err)
	}
	body = valid("good") + "," + valid("broken") + "," + valid("broken")
	if err := verify("broken"); !errors.Is(err, errMalformedAppleKey) {
		t.Fatalf("duplicate signing kid must not be resolved by entry order: %v", err)
	}
	if !p.lastRefresh.Equal(previous) || len(p.jwks) != 1 || p.jwks["old"] == nil {
		t.Fatal("partial JWKS replaced a previously valid cache")
	}
	before := calls
	if err := verify("old"); err != nil || calls != before {
		t.Fatalf("previous key must remain available offline: %v", err)
	}
	body = valid("broken")
	if err := verify("broken"); err != nil || calls != before+1 {
		t.Fatalf("expected immediate recovery after partial JWKS: %v", err)
	}
}

func TestAppleProvider_JWKSRejectsOversizedResponse(t *testing.T) {
	key := generateTestRSAKey(t)
	// 即使前 1 MiB 是完整可解析的 JSON，也不能缓存被截断的响应。
	valid := fmt.Sprintf(`{"keys":[{"kty":"RSA","kid":%q,"n":%q,"e":%q}]}`,
		testAppleKid, base64URLBigInt(key.N), base64URLExponent(key.E))
	body := valid + strings.Repeat(" ", (1<<20)-len(valid)) + "!"
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"}, WithHTTPTransport(appleRTFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})))
	_, err := p.publicKey(context.Background(), testAppleKid)
	var fetchErr *jwksFetchError
	if !errors.As(err, &fetchErr) || !p.lastRefresh.IsZero() || len(p.jwks) != 0 {
		t.Fatalf("oversized response must be an upstream failure without a cache update: %v", err)
	}
}

func TestAppleProvider_JWKSNonOKStatusAndRecovery(t *testing.T) {
	// 不依赖本地端口：验证非 200 状态码不返回 ErrInvalidToken、不更新 lastRefresh、恢复 200 后可立即验签通过，
	// 同时验证缓存中不存在的 kid 仍映射为 ErrInvalidToken。
	key := generateTestRSAKey(t)
	jwksPayload, err := json.Marshal(map[string]any{
		"keys": []map[string]string{
			{
				"kty": "RSA", "kid": testAppleKid, "use": "sig", "alg": "RS256",
				"n": base64URLBigInt(key.N), "e": base64URLExponent(key.E),
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}

	var calls atomic.Int32
	p := NewAppleProvider(AppleConfig{ClientID: "client-1"}, WithHTTPTransport(appleRTFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Body:       io.NopCloser(strings.NewReader("rate limit secret body")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(jwksPayload)),
		}, nil
	})))

	validToken := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))
	_, err = p.Verify(context.Background(), VerifyRequest{IDToken: validToken})
	if err == nil {
		t.Fatal("expected error when JWKS returns 429")
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Fatalf("JWKS HTTP 429 must not be classified as ErrInvalidToken, got %v", err)
	}
	if !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("expected status 429 in error, got %v", err)
	}
	if strings.Contains(err.Error(), "rate limit secret body") {
		t.Fatalf("JWKS error leaked body: %q", err.Error())
	}

	// 上游恢复 200 后，因上次刷新失败未写入 lastRefresh，应立即重试并验签成功。
	identity, err := p.Verify(context.Background(), VerifyRequest{IDToken: validToken})
	if err != nil {
		t.Fatalf("expected immediate recovery after JWKS returns 200, got %v", err)
	}
	if identity.OpenID != "sub-1" {
		t.Fatalf("OpenID = %q, want sub-1", identity.OpenID)
	}

	// JWKS 成功加载后，未知 kid 仍应作为令牌错误返回 ErrInvalidToken。
	unknownKidToken := signAppleTestToken(t, key, "unknown-kid", defaultAppleClaims("client-1", "sub-1"))
	_, err = p.Verify(context.Background(), VerifyRequest{IDToken: unknownKidToken})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("unknown kid must remain ErrInvalidToken, got %v", err)
	}
}

func TestAppleProvider_JWKSTransportAndRedirectErrorSanitized(t *testing.T) {
	key := generateTestRSAKey(t)
	tokenStr := signAppleTestToken(t, key, testAppleKid, defaultAppleClaims("client-1", "sub-1"))

	t.Run("transport error preserves url.Error without secrets or ErrInvalidToken", func(t *testing.T) {
		p := NewAppleProvider(AppleConfig{ClientID: "client-1"}, WithHTTPTransport(appleRTFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial failure")
		})))
		p.jwksURL = "https://user:apple-secret-pw@appleid.apple.com/auth/keys?secret_q=apple-secret-qs"

		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if err == nil {
			t.Fatal("expected transport error")
		}
		if errors.Is(err, ErrInvalidToken) {
			t.Fatalf("transport error must not be ErrInvalidToken, got %v", err)
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			t.Fatalf("expected *url.Error, got %T: %v", err, err)
		}
		if strings.Contains(err.Error(), "apple-secret-pw") || strings.Contains(err.Error(), "apple-secret-qs") ||
			strings.Contains(urlErr.URL, "apple-secret-pw") || strings.Contains(urlErr.URL, "apple-secret-qs") {
			t.Fatalf("error leaked URL secrets: err=%q url=%q", err.Error(), urlErr.URL)
		}
	})

	t.Run("unparseable redirect Location does not leak secret or become ErrInvalidToken", func(t *testing.T) {
		const fakeSecret = "fake-apple-redirect-secret"
		p := NewAppleProvider(AppleConfig{ClientID: "client-1"}, WithHTTPTransport(appleRTFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://127.0.0.1/%zz?secret=" + fakeSecret}},
				Body:       http.NoBody,
			}, nil
		})))

		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if err == nil {
			t.Fatal("expected redirect parse error")
		}
		if errors.Is(err, ErrInvalidToken) {
			t.Fatalf("redirect parse error must not be ErrInvalidToken, got %v", err)
		}
		if strings.Contains(err.Error(), fakeSecret) || strings.Contains(err.Error(), "%zz") {
			t.Fatalf("redirect error leaked location/secret: %q", err.Error())
		}
	})
}

func TestAppleProvider_RequiredAudienceAndExpiration(t *testing.T) {
	key := generateTestRSAKey(t)
	srv := newAppleJWKSServer(t, &key.PublicKey, testAppleKid)
	defer srv.Close()

	p := NewAppleProvider(AppleConfig{ClientID: "client-1"})
	p.jwksURL = srv.URL
	p.client = srv.Client()

	t.Run("single client_id in aud array accepted", func(t *testing.T) {
		claims := defaultAppleClaims("", "apple-sub-arr")
		claims["aud"] = []string{"client-1"}
		tokenStr := signAppleTestToken(t, key, testAppleKid, claims)

		identity, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if err != nil {
			t.Fatalf("expected array aud containing client_id to succeed, got %v", err)
		}
		if identity.OpenID != "apple-sub-arr" {
			t.Fatalf("OpenID = %q, want apple-sub-arr", identity.OpenID)
		}
	})

	t.Run("extra audience rejected", func(t *testing.T) {
		claims := defaultAppleClaims("", "apple-sub-multiple-aud")
		claims["aud"] = []string{"other-client", "client-1"}
		tokenStr := signAppleTestToken(t, key, testAppleKid, claims)

		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken for untrusted additional audience, got %v", err)
		}
	})

	t.Run("missing exp claim rejected", func(t *testing.T) {
		claims := defaultAppleClaims("client-1", "apple-sub-no-exp")
		delete(claims, "exp")
		tokenStr := signAppleTestToken(t, key, testAppleKid, claims)

		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken for missing exp, got %v", err)
		}
	})

	t.Run("expired token rejected", func(t *testing.T) {
		claims := defaultAppleClaims("client-1", "apple-sub-expired")
		claims["exp"] = time.Now().Add(-time.Hour).Unix()
		tokenStr := signAppleTestToken(t, key, testAppleKid, claims)

		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken for expired token, got %v", err)
		}
	})

	t.Run("missing aud claim rejected", func(t *testing.T) {
		claims := defaultAppleClaims("", "apple-sub-no-aud")
		delete(claims, "aud")
		tokenStr := signAppleTestToken(t, key, testAppleKid, claims)

		_, err := p.Verify(context.Background(), VerifyRequest{IDToken: tokenStr})
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken for missing aud, got %v", err)
		}
	})
}
