//go:build integration

package e2e_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/internal/app"
	"backend/internal/auth"
	"backend/pkg/errcode"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// 不同实例使用同一数据库和 Redis 命名空间，但签发配置和连接池相互独立。
func TestJWTRollingRotation(t *testing.T) {
	const oldKey = "rotation-test-original-secret-material"
	const newKey = "rotation-test-replacement-secret-material"
	prefix := "rotation-" + uuid.NewString()
	start := func(active string, keys map[string]string, legacy string) string {
		t.Helper()
		cfg := *e2eApp.Cfg
		cfg.RedisKeyPrefix = prefix
		cfg.JWTActiveKID, cfg.JWTKeys, cfg.JWTSecret = active, keys, legacy
		a, err := app.New(t.Context(), &cfg, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		srv := httptest.NewServer(a.Router)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	client := &http.Client{Timeout: 15 * time.Second}
	request := func(base, path, access string, payload map[string]string, want int) json.RawMessage {
		t.Helper()
		method := http.MethodPost
		if payload == nil {
			method = http.MethodGet
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if payload == nil {
			data = nil
		}
		req, err := http.NewRequestWithContext(t.Context(), method, base+"/api/v1/"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var body apiResponse
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		code := 0
		if want == http.StatusUnauthorized {
			code = errcode.ErrInvalidToken.Code
		}
		if res.StatusCode != want || body.Code != code {
			t.Fatalf("%s: got HTTP %d/%d, want %d/%d", path, res.StatusCode, body.Code, want, code)
		}
		return body.Data
	}
	checkKID := func(pair tokenPair, want string) {
		t.Helper()
		for _, raw := range []string{pair.AccessToken, pair.RefreshToken} {
			tok, _, err := jwt.NewParser().ParseUnverified(raw, &auth.Claims{})
			if err != nil || tok.Header["kid"] != want {
				t.Fatalf("expected token pair signed with kid %q: %v", want, err)
			}
		}
	}
	single := start("", nil, oldKey)
	phone := uniquePhone()
	credentials := map[string]string{"grant_type": "password", "phone": phone, "password": "TestPass123!", "code": "123456"}
	request(single, "auth/register", "", credentials, http.StatusOK)
	delete(credentials, "code")
	login := func(base string) loginData {
		t.Helper()
		var data loginData
		if err := json.Unmarshal(request(base, "auth/login", "", credentials, http.StatusOK), &data); err != nil || data.User.ID == "" {
			t.Fatalf("login: %v", err)
		}
		return data
	}
	old := login(single)
	checkKID(old.Tokens, auth.DefaultKeyID)
	profile := func(base string, pair tokenPair, want int) {
		t.Helper()
		data := request(base, "user/profile", pair.AccessToken, nil, want)
		if want == http.StatusOK {
			var user struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(data, &user); err != nil || user.ID != old.User.ID {
				t.Fatalf("profile identity mismatch: %v", err)
			}
		}
	}
	refresh := func(base string, pair tokenPair, want int) tokenPair {
		t.Helper()
		data := request(base, "auth/refresh", "", map[string]string{"refresh_token": pair.RefreshToken}, want)
		var next tokenPair
		if want == http.StatusOK {
			if err := json.Unmarshal(data, &next); err != nil {
				t.Fatal(err)
			}
			checkKID(next, "k2")
		}
		return next
	}

	ring := map[string]string{auth.DefaultKeyID: oldKey, "k2": newKey}
	prepared := start(auth.DefaultKeyID, ring, oldKey)
	profile(prepared, old.Tokens, http.StatusOK)
	// 另开一个会话，保留未消费的旧 refresh，避免因黑名单而误判为密钥退役。
	untouched := login(prepared).Tokens
	checkKID(untouched, auth.DefaultKeyID)
	profile(single, untouched, http.StatusOK)
	switched := start("k2", ring, oldKey)
	profile(switched, untouched, http.StatusOK)
	fresh := refresh(switched, old.Tokens, http.StatusOK)
	profile(prepared, fresh, http.StatusOK)

	retired := start("k2", map[string]string{"k2": newKey}, "")
	profile(retired, untouched, http.StatusUnauthorized)
	refresh(retired, untouched, http.StatusUnauthorized)
	// 同一旧票在仍保留旧密钥的实例上能刷新，证明拒绝原因不是会话失效。
	profile(retired, refresh(switched, untouched, http.StatusOK), http.StatusOK)
	profile(retired, fresh, http.StatusOK)
	next := refresh(retired, fresh, http.StatusOK)
	profile(switched, next, http.StatusOK)
	// 重放由另一实例识别，并在共享 Redis 中吊销刚换发的整族会话。
	refresh(prepared, fresh, http.StatusUnauthorized)
	profile(retired, next, http.StatusUnauthorized)
	refresh(retired, next, http.StatusUnauthorized)
}
