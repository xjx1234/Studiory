//go:build integration

package e2e_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"backend/internal/repo"
	factory "backend/internal/repo/factory"
)

func TestHealthAndReady(t *testing.T) {
	w, body := doJSON(t, http.MethodGet, "/health", nil)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("health: http=%d code=%d", w.Code, body.Code)
	}

	w, body = doJSON(t, http.MethodGet, "/ready", nil)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("ready: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}
}

func TestAuthRegisterLoginProfile(t *testing.T) {
	phone := uniquePhone()
	login := registerAndLogin(t, phone, "Str0ng!Pass")

	w, body := doJSON(t, http.MethodGet, "/api/v1/user/profile", nil, bearer(login.Tokens.AccessToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("profile: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	var profile struct {
		ID    string `json:"id"`
		Phone string `json:"phone"`
		Role  string `json:"role"`
	}
	if err := json.Unmarshal(body.Data, &profile); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	if profile.ID != login.User.ID || profile.Role != repo.RoleUser {
		t.Fatalf("profile mismatch: %+v login=%+v", profile, login.User)
	}
	if profile.Phone != phone {
		t.Errorf("phone = %q, want %q", profile.Phone, phone)
	}
}

func TestTodoLifecycle(t *testing.T) {
	login := registerAndLogin(t, uniquePhone(), "Str0ng!Pass")
	token := login.Tokens.AccessToken

	w, body := doJSON(t, http.MethodPost, "/api/v1/user/todos", map[string]any{
		"title": "e2e todo",
	}, bearer(token)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("create todo: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	var created struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Done  bool   `json:"done"`
	}
	if err := json.Unmarshal(body.Data, &created); err != nil {
		t.Fatalf("decode todo: %v", err)
	}
	if created.Title != "e2e todo" || created.Done {
		t.Fatalf("unexpected todo: %+v", created)
	}

	w, body = doJSON(t, http.MethodGet, "/api/v1/user/todos?page=1&page_size=20", nil, bearer(token)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("list todos: http=%d code=%d", w.Code, body.Code)
	}

	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(body.Data, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.Total < 1 {
		t.Fatalf("expected at least 1 todo, got %+v", list)
	}

	checkOwnedCursor(t, "/api/v1/user/todos", token, created.ID)

	w, body = doJSON(t, http.MethodPatch, "/api/v1/user/todos/"+created.ID, map[string]any{
		"title": "updated",
		"done":  true,
	}, bearer(token)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("update todo: http=%d code=%d", w.Code, body.Code)
	}

	w, body = doJSON(t, http.MethodDelete, "/api/v1/user/todos/"+created.ID, nil, bearer(token)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("delete todo: http=%d code=%d", w.Code, body.Code)
	}
}

func TestRefreshAndLogout(t *testing.T) {
	login := registerAndLogin(t, uniquePhone(), "Str0ng!Pass")

	w, body := doJSON(t, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
		"refresh_token": login.Tokens.RefreshToken,
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("refresh: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	var refreshed tokenPair
	if err := json.Unmarshal(body.Data, &refreshed); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	if refreshed.AccessToken == "" || refreshed.RefreshToken == "" {
		t.Fatal("expected new token pair")
	}

	w, body = doJSON(t, http.MethodPost, "/api/v1/auth/logout", map[string]any{
		"refresh_token": refreshed.RefreshToken,
	}, bearer(refreshed.AccessToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("logout: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	// 旧 refresh token 不可再次刷新
	w, body = doJSON(t, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
		"refresh_token": refreshed.RefreshToken,
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("refresh after logout: http=%d want 401", w.Code)
	}
}

// TestRefreshReplayRevokesSession 验证 refresh token 重放会吊销整族会话：
// 旧 token 重放返回 401，且第一次刷新拿到的新 refresh/access token 立即失效。
func TestRefreshReplayRevokesSession(t *testing.T) {
	login := registerAndLogin(t, uniquePhone(), "Str0ng!Pass")

	w, body := doJSON(t, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
		"refresh_token": login.Tokens.RefreshToken,
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("refresh: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}
	var refreshed tokenPair
	if err := json.Unmarshal(body.Data, &refreshed); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}

	// 重放旧 refresh token：401，并触发整族吊销。
	w, _ = doJSON(t, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
		"refresh_token": login.Tokens.RefreshToken,
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("replay: http=%d want 401", w.Code)
	}

	// 家族吊销后：新 refresh token 与 access token 都不能再用。
	w, _ = doJSON(t, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
		"refresh_token": refreshed.RefreshToken,
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("refresh after replay: http=%d want 401", w.Code)
	}
	w, _ = doJSON(t, http.MethodGet, "/api/v1/user/profile", nil, bearer(refreshed.AccessToken)...)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("access after replay: http=%d want 401", w.Code)
	}
}

// TestResetPassword 验证「忘记密码」主路径：注册后凭验证码重置密码，
// 旧密码与旧 token 立即失效，新密码可正常登录。
func TestResetPassword(t *testing.T) {
	phone := uniquePhone()
	login := registerAndLogin(t, phone, "Str0ng!Pass")

	// mock 模式下 Redis 无码时固定码 123456 直接通过，无需真的走 send-code。
	w, body := doJSON(t, http.MethodPost, "/api/v1/auth/reset-password", map[string]any{
		"phone":        phone,
		"code":         "123456",
		"new_password": "NewPass123",
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("reset password: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	var result struct {
		SessionsRevoked *bool `json:"sessions_revoked"`
	}
	if err := json.Unmarshal(body.Data, &result); err != nil || result.SessionsRevoked == nil || !*result.SessionsRevoked {
		t.Fatalf("reset result must confirm revocation: %s (err=%v)", body.Data, err)
	}

	// 旧密码失效
	w, _ = doJSON(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"grant_type": "password",
		"phone":      phone,
		"password":   "Str0ng!Pass",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password: http=%d want 401", w.Code)
	}

	// 旧 access/refresh token 失效
	w, _ = doJSON(t, http.MethodGet, "/api/v1/user/profile", nil, bearer(login.Tokens.AccessToken)...)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("old access token: http=%d want 401", w.Code)
	}
	w, _ = doJSON(t, http.MethodPost, "/api/v1/auth/refresh", map[string]any{
		"refresh_token": login.Tokens.RefreshToken,
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("old refresh token: http=%d want 401", w.Code)
	}

	// 新密码可登录
	w, body = doJSON(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"grant_type": "password",
		"phone":      phone,
		"password":   "NewPass123",
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("login with new password: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}
}

func TestAdminUsersFlow(t *testing.T) {
	const adminPass = "Admin!Pass1"
	adminPhone := uniquePhone()
	createAdminUser(t, adminPhone, adminPass)

	w, body := doJSON(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"grant_type": "password",
		"phone":      adminPhone,
		"password":   adminPass,
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("admin login: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}
	var adminLogin loginData
	if err := json.Unmarshal(body.Data, &adminLogin); err != nil {
		t.Fatalf("decode admin login: %v", err)
	}
	if adminLogin.User.Role != repo.RoleAdmin {
		t.Fatalf("role = %q, want admin", adminLogin.User.Role)
	}
	adminToken := adminLogin.Tokens.AccessToken

	w, body = doJSON(t, http.MethodGet, "/api/v1/admin/ping", nil, bearer(adminToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("admin ping: http=%d code=%d", w.Code, body.Code)
	}

	// 普通用户不能访问 admin
	userLogin := registerAndLogin(t, uniquePhone(), "Str0ng!Pass")
	w, body = doJSON(t, http.MethodGet, "/api/v1/admin/ping", nil, bearer(userLogin.Tokens.AccessToken)...)
	if w.Code != http.StatusForbidden || body.Code != 10007 {
		t.Fatalf("user admin ping: http=%d code=%d want 403/10007", w.Code, body.Code)
	}

	w, body = doJSON(t, http.MethodGet, "/api/v1/admin/users?page=1&page_size=10", nil, bearer(adminToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("admin list users: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(body.Data, &list); err != nil {
		t.Fatalf("decode admin list: %v", err)
	}
	if list.Total < 2 {
		t.Fatalf("expected at least admin + user, total=%d", list.Total)
	}

	// 与原列表前两条对照；验证真实路由、鉴权、微秒时间和连续翻页。
	const cursorPath = "/api/v1/admin/users/cursor?page_size=1"
	w, _ = doJSON(t, http.MethodGet, cursorPath, nil, bearer(userLogin.Tokens.AccessToken)...)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin cursor: HTTP %d", w.Code)
	}
	w, _ = doJSON(t, http.MethodGet, cursorPath+"&cursor=bad", nil, bearer(adminToken)...)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor: HTTP %d", w.Code)
	}
	if len(list.Items) < 2 {
		t.Fatal("need at least two users")
	}
	next := ""
	for i := 0; i < 2; i++ {
		w, body = doJSON(t, http.MethodGet, cursorPath+"&cursor="+next, nil, bearer(adminToken)...)
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Next string `json:"next_cursor"`
		}
		if err := json.Unmarshal(body.Data, &page); err != nil || w.Code != http.StatusOK || body.Code != 0 || len(page.Items) != 1 || page.Items[0].ID != list.Items[i].ID || (i == 0 && page.Next == "") {
			t.Fatalf("cursor page %d: HTTP %d/%d decode=%v items=%d", i, w.Code, body.Code, err, len(page.Items))
		}
		next = page.Next
	}

	w, body = doJSON(t, http.MethodGet, "/api/v1/admin/users/"+userLogin.User.ID, nil, bearer(adminToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("admin get user: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	// 真实触发一次审计写入（提权到 admin 不会命中 LastAdmin，且目标非操作者）。
	w, body = doJSON(t, http.MethodPatch, "/api/v1/admin/users/"+userLogin.User.ID+"/role", map[string]any{
		"role": "admin",
	}, bearer(adminToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("admin update role: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	assertAdminAudit(t, adminLogin.User.ID, userLogin.User.ID, "user.role.update",
		`{"role": "user"}`, `{"role": "admin"}`)
}

// auditQuery 返回审计直查 SQL，按驱动选择方言细节：占位符（PG `$N` / MySQL `?`）
// 与列文本转换（PG `::text` / MySQL `CAST AS CHAR`），后续加断言场景只改这一处。
func auditQuery(driver string) string {
	if driver == factory.DriverMySQL {
		return `SELECT CAST(operator_id AS CHAR), CAST(before_value AS CHAR), CAST(after_value AS CHAR)
		   FROM admin_audit_logs
		  WHERE action = ? AND target_id = ?
		  ORDER BY created_at DESC
		  LIMIT 1`
	}
	return `SELECT operator_id::text, before_value::text, after_value::text
		   FROM admin_audit_logs
		  WHERE action = $1 AND target_id = $2
		  ORDER BY created_at DESC
		  LIMIT 1`
}

// assertAdminAudit 经 app 持有的 SQLDB 直查审计表，验证一次审计写入。
// 夹具只含单键 map，避免多键顺序与格式差异；before/after 用 NullString 区分
// SQL NULL 与 JSON null（后者文本为 "null"）。
func assertAdminAudit(t *testing.T, operatorID, targetID, action, wantBefore, wantAfter string) {
	t.Helper()

	var (
		gotOperator string
		before      sql.NullString
		after       sql.NullString
	)
	err := e2eApp.SQLDB.QueryRowContext(context.Background(), auditQuery(e2eDBDriver), action, targetID).
		Scan(&gotOperator, &before, &after)
	if err != nil {
		t.Fatalf("query admin_audit_logs: %v", err)
	}
	if gotOperator != operatorID {
		t.Errorf("audit operator = %q, want %q", gotOperator, operatorID)
	}
	if !before.Valid || before.String != wantBefore {
		t.Errorf("audit before = %#v, want %q", before, wantBefore)
	}
	if !after.Valid || after.String != wantAfter {
		t.Errorf("audit after = %#v, want %q", after, wantAfter)
	}
}

func TestOAuthDevModeLogin(t *testing.T) {
	openID := "wx_e2e_" + uniquePhone()
	w, body := doJSON(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"grant_type": "oauth",
		"provider":   "wechat",
		"open_id":    openID,
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("oauth login: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}

	var data loginData
	if err := json.Unmarshal(body.Data, &data); err != nil {
		t.Fatalf("decode oauth login: %v", err)
	}
	if data.Tokens.AccessToken == "" {
		t.Fatal("expected tokens from oauth login")
	}

	w, body = doJSON(t, http.MethodGet, "/api/v1/user/profile", nil, bearer(data.Tokens.AccessToken)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("oauth profile: http=%d code=%d", w.Code, body.Code)
	}
}
