package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"backend/internal/auth"
	"backend/internal/config"
	"backend/internal/http/middleware"
	"backend/internal/repo"
	adminservice "backend/internal/service/admin"
	authservice "backend/internal/service/auth"
	"backend/internal/service/domainerr"
	todoservice "backend/internal/service/todo"
	userservice "backend/internal/service/user"
	"backend/pkg/errcode"
	"backend/pkg/pagination"
	"backend/pkg/resp"
	pkgvalidator "backend/pkg/validator"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	// 注册自定义校验规则（phone_cn / strong_password 等），否则绑定会 panic。
	pkgvalidator.Init()
	os.Exit(m.Run())
}

// apiResponse 是统一响应体的解码结构。
type apiResponse struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// testServer 持有可在每个用例中覆写的 fake service。
type testServer struct {
	// scaffold:test-fields
	auth  *fakeAuthService
	user  *fakeUserService
	todo  *fakeTodoService
	admin *fakeAdminService
}

// newTestServices 统一装配所有 fake service；新增业务模块时只需在这里加一项，
// 路由用例通过 newTestModules 自动带上，不必逐个改写构造点。
func newTestServices() *testServer {
	return &testServer{
		// scaffold:test-services
		auth:  &fakeAuthService{},
		user:  &fakeUserService{},
		todo:  &fakeTodoService{},
		admin: &fakeAdminService{},
	}
}

// fakeAuthMiddleware 模拟鉴权：读取测试头 X-Test-UserID / X-Test-Role。
// 缺少 userID 时返回 401，模拟未登录。
func fakeAuthMiddleware(c *gin.Context) {
	uid := c.GetHeader("X-Test-UserID")
	if uid == "" {
		resp.Fail(c, errcode.ErrUnauthorized)
		return
	}
	c.Set(middleware.ContextKeyUserID, uid)
	role := c.GetHeader("X-Test-Role")
	if role == "" {
		role = repo.RoleUser
	}
	c.Set(middleware.ContextKeyUserRole, role)
	c.Next()
}

func newTestServer(t *testing.T) (*gin.Engine, *testServer) {
	t.Helper()

	ts := newTestServices()

	deps := &Deps{
		Cfg:     &config.Config{AppEnv: "test", CORSAllowOrigins: []string{"*"}},
		Modules: newTestModules(ts, fakeAuthMiddleware, func(c *gin.Context) { c.Next() }),
		ReadyChecks: []ReadyCheck{
			{Name: "noop", Check: func(context.Context) error { return nil }},
		},
	}

	r, err := NewRouter(deps)
	if err != nil {
		t.Fatalf("NewRouter() error = %v", err)
	}
	return r, ts
}

// doJSON 发起一次请求；headers 为可选的额外请求头（key,value 成对）。
func doJSON(t *testing.T, r *gin.Engine, method, path string, body any, headers ...string) (*httptest.ResponseRecorder, apiResponse) {
	t.Helper()

	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}

	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var parsed apiResponse
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal response (%s): %v", w.Body.String(), err)
		}
	}
	return w, parsed
}

func assertStatusCode(t *testing.T, w *httptest.ResponseRecorder, body apiResponse, wantHTTP, wantCode int) {
	t.Helper()
	if w.Code != wantHTTP {
		t.Errorf("HTTP status = %d, want %d (body=%s)", w.Code, wantHTTP, w.Body.String())
	}
	if body.Code != wantCode {
		t.Errorf("biz code = %d, want %d (body=%s)", body.Code, wantCode, w.Body.String())
	}
}

const authedUser = "user-1"

func authHeaders(role string) []string {
	return []string{"X-Test-UserID", authedUser, "X-Test-Role", role}
}

// ── 健康检查 ───────────────────────────────────────────────────────────────────

func TestHealth(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/health", nil)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestReady(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/ready", nil)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

// ── 认证 ───────────────────────────────────────────────────────────────────────

func TestLogin_Success(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/login", gin.H{
		"grant_type": "password",
		"account":    "13800138000",
		"password":   "secret",
	})
	assertStatusCode(t, w, body, http.StatusOK, 0)

	var result auth.LoginResult
	if err := json.Unmarshal(body.Data, &result); err != nil {
		t.Fatalf("decode data: %v", err)
	}
	if result.Tokens == nil || result.Tokens.AccessToken == "" {
		t.Errorf("expected access token in response, got %+v", result.Tokens)
	}
}

func TestLogin_ValidationError(t *testing.T) {
	r, _ := newTestServer(t)
	// 缺少必填的 grant_type → 参数校验失败 400 / 20002
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/login", gin.H{
		"account":  "13800138000",
		"password": "secret",
	})
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestLogin_InvalidCredentials(t *testing.T) {
	r, ts := newTestServer(t)
	ts.auth.loginFn = func(context.Context, *auth.LoginRequest) (*auth.LoginResult, error) {
		return nil, domainerr.New(domainerr.CodeInvalidCredentials, "invalid credentials")
	}
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/login", gin.H{
		"grant_type": "password",
		"account":    "13800138000",
		"password":   "wrong",
	})
	assertStatusCode(t, w, body, http.StatusUnauthorized, errcode.ErrInvalidCredentials.Code)
}

func TestLogin_AccountLocked(t *testing.T) {
	r, ts := newTestServer(t)
	ts.auth.loginFn = func(context.Context, *auth.LoginRequest) (*auth.LoginResult, error) {
		return nil, domainerr.New(domainerr.CodeAccountLocked, "account locked")
	}
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/login", gin.H{
		"grant_type": "password",
		"account":    "13800138000",
		"password":   "wrong",
	})
	assertStatusCode(t, w, body, http.StatusTooManyRequests, errcode.ErrAccountLocked.Code)
}

func TestRegister_Success(t *testing.T) {
	r, ts := newTestServer(t)

	var got *authservice.RegisterInput
	ts.auth.registerFn = func(_ context.Context, in *authservice.RegisterInput) (*auth.LoginResult, error) {
		got = in
		return defaultLoginResult(), nil
	}

	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/register", gin.H{
		"grant_type": "password",
		"phone":      "13800138000",
		"code":       "123456",
		"password":   "Str0ng!Pass",
	})
	assertStatusCode(t, w, body, http.StatusOK, 0)

	// 验证码必须原样透传到 service：归属校验（防抢注）只在 service 层做。
	if got == nil {
		t.Fatal("register service was not called")
	}
	if got.Code != "123456" {
		t.Errorf("service input code = %q, want 123456（handler 不能丢掉验证码字段）", got.Code)
	}
	if got.Phone != "13800138000" || got.Email != "" {
		t.Errorf("service input identifiers = phone %q email %q", got.Phone, got.Email)
	}
}

// TestRegister_PasswordIdentifierRules 覆盖 handler 的跨字段规则：
// 标识必填、只能填一个、code_type 要与标识一致（service 层还有同样的兜底）。
func TestRegister_PasswordIdentifierRules(t *testing.T) {
	tests := []struct {
		name    string
		payload gin.H
	}{
		{"missing identifier", gin.H{"grant_type": "password", "password": "Str0ng!Pass", "code": "123456"}},
		{"both identifiers", gin.H{
			"grant_type": "password", "phone": "13800138000", "email": "a@example.com",
			"password": "Str0ng!Pass", "code": "123456",
		}},
		{"code_type mismatch", gin.H{
			"grant_type": "password", "phone": "13800138000", "code_type": "email",
			"password": "Str0ng!Pass", "code": "123456",
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, ts := newTestServer(t)
			ts.auth.registerFn = func(context.Context, *authservice.RegisterInput) (*auth.LoginResult, error) {
				t.Error("service must not be reached when the identifier rules fail")
				return defaultLoginResult(), nil
			}

			w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/register", tt.payload)
			assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrBadRequest.Code)
		})
	}
}

func TestRegister_CodeGrantStillWorks(t *testing.T) {
	r, ts := newTestServer(t)

	var got *authservice.RegisterInput
	ts.auth.registerFn = func(_ context.Context, in *authservice.RegisterInput) (*auth.LoginResult, error) {
		got = in
		return defaultLoginResult(), nil
	}

	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/register", gin.H{
		"grant_type": "code",
		"code_type":  "email",
		"email":      "new@example.com",
		"code":       "123456",
	})
	assertStatusCode(t, w, body, http.StatusOK, 0)
	if got == nil || got.CodeType != "email" || got.Email != "new@example.com" {
		t.Errorf("service input = %+v, want email code grant", got)
	}
}

// ── 用户资料（受保护）─────────────────────────────────────────────────────────

func TestGetProfile_Unauthorized(t *testing.T) {
	r, _ := newTestServer(t)
	// 不带 X-Test-UserID → fake 鉴权返回 401
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/user/profile", nil)
	assertStatusCode(t, w, body, http.StatusUnauthorized, errcode.ErrUnauthorized.Code)
}

func TestGetProfile_Success(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/user/profile", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)

	var profile userservice.ProfileResult
	if err := json.Unmarshal(body.Data, &profile); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	if profile.ID != authedUser {
		t.Errorf("profile.ID = %q, want %q", profile.ID, authedUser)
	}
}

func TestUpdateProfile_EmptyBody(t *testing.T) {
	r, _ := newTestServer(t)
	// nickname 和 avatar 都未提供（nil）→ handler 返回 ErrValidation；
	// 显式空串是「清空该字段」的合法输入，见 user_patch_test.go。
	w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/profile", gin.H{}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestChangePassword_WeakNewPassword(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/password", gin.H{
		"old_password": "whatever",
		"new_password": "123",
	}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestChangePassword_WrongOldPassword(t *testing.T) {
	r, ts := newTestServer(t)
	ts.user.changePasswordFn = func(context.Context, string, *userservice.ChangePasswordInput) (bool, error) {
		return false, domainerr.New(domainerr.CodeWrongPassword, "old password mismatch")
	}
	w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/password", gin.H{
		"old_password": "wrong",
		"new_password": "Str0ng!Pass",
	}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusUnauthorized, errcode.ErrWrongPassword.Code)
}

func TestChangePassword_ReportsSessionRevocation(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		r, ts := newTestServer(t)
		ts.user.changePasswordFn = func(context.Context, string, *userservice.ChangePasswordInput) (bool, error) {
			return revoked, nil
		}
		w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/password", gin.H{
			"old_password": "OldPass123",
			"new_password": "NewPass456",
		}, authHeaders(repo.RoleUser)...)
		assertStatusCode(t, w, body, http.StatusOK, 0)

		var data struct {
			SessionsRevoked *bool `json:"sessions_revoked"`
		}
		if err := json.Unmarshal(body.Data, &data); err != nil {
			t.Fatalf("unmarshal data: %v", err)
		}
		if data.SessionsRevoked == nil || *data.SessionsRevoked != revoked {
			t.Fatalf("sessions_revoked = %v, want %v", data.SessionsRevoked, revoked)
		}
	}
}

// ── Todo（受保护）─────────────────────────────────────────────────────────────

func TestTodoCursorParameters(t *testing.T) {
	r, ts := newTestServer(t)
	const route = "/api/v1/user/todos/cursor"
	calls := 0
	ts.todo.cursorFn = func(_ context.Context, userID, token string, limit int) (pagination.CursorPage[todoservice.Item], error) {
		calls++
		if userID != authedUser || token != "next" || limit != 7 {
			t.Fatalf("unexpected params: %s %s %d", userID, token, limit)
		}
		return pagination.CursorPage[todoservice.Item]{Items: []todoservice.Item{}}, nil
	}
	w, body := doJSON(t, r, http.MethodGet, route, nil)
	assertStatusCode(t, w, body, http.StatusUnauthorized, errcode.ErrUnauthorized.Code)
	w, body = doJSON(t, r, http.MethodGet, route+"?page=2", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrBadRequest.Code)
	w, body = doJSON(t, r, http.MethodGet, route+"?cursor=next&limit=7", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
	if calls != 1 {
		t.Fatalf("cursor calls: %d", calls)
	}
}

func TestCreateTodo_Success(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/user/todos", gin.H{
		"title": "buy milk",
	}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestCreateTodo_ValidationError(t *testing.T) {
	r, _ := newTestServer(t)
	// title 为空 → 校验失败
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/user/todos", gin.H{
		"title": "",
	}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestGetTodo_NotFound(t *testing.T) {
	r, ts := newTestServer(t)
	ts.todo.getFn = func(context.Context, string, string) (*todoservice.Item, error) {
		return nil, domainerr.New(domainerr.CodeNotFound, "todo not found")
	}
	w, body := doJSON(t, r, http.MethodGet,
		"/api/v1/user/todos/11111111-1111-1111-1111-111111111111", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusNotFound, errcode.ErrNotFound.Code)
}

func TestGetTodo_InvalidUUID(t *testing.T) {
	r, _ := newTestServer(t)
	// 非法 uuid → uri 绑定校验失败 400
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/user/todos/not-a-uuid", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestDeleteTodo_Success(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodDelete,
		"/api/v1/user/todos/11111111-1111-1111-1111-111111111111", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

// ── 管理员（受保护 + RequireRoleDB）───────────────────────────────────────────

func TestAdminPing_AsAdmin(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/ping", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestAdminPing_AsUserForbidden(t *testing.T) {
	r, _ := newTestServer(t)
	// 普通用户角色 → RequireRoleDB 拦截 403
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/ping", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusForbidden, errcode.ErrForbidden.Code)
}

// TestAdminRoute_RejectsStaleRoleToken 是验收②的回归：用户已被降权，但旧令牌里的
// role claim 还是 admin（吊销可能失败、补偿可能未完成）。敏感路由以 DB 角色为准，
// 必须直接拒绝，不能等 Redis 吊销生效。
func TestAdminRoute_RejectsStaleRoleToken(t *testing.T) {
	r, ts := newTestServer(t)
	ts.admin.authorizeFn = func(context.Context, string) (string, error) {
		return repo.RoleUser, nil
	}

	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/ping", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusForbidden, errcode.ErrForbidden.Code)
}

// TestAdminRoute_RejectsDisabledAccount 账号已禁用时，即使令牌 claim 是 admin 也拒绝。
func TestAdminRoute_RejectsDisabledAccount(t *testing.T) {
	r, ts := newTestServer(t)
	ts.admin.authorizeFn = func(context.Context, string) (string, error) {
		return "", domainerr.New(domainerr.CodeAccountDisabled, "disabled")
	}

	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/ping", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusForbidden, errcode.ErrAccountDisabled.Code)
}

// TestAdminRoute_FailsClosedWhenLookupFails DB 查询失败必须拒绝（500），
// 不能因为查不到就退回「只信任 JWT」。
func TestAdminRoute_FailsClosedWhenLookupFails(t *testing.T) {
	r, ts := newTestServer(t)
	ts.admin.authorizeFn = func(context.Context, string) (string, error) {
		return "", domainerr.New(domainerr.CodeInternal, "db down")
	}

	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/ping", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusInternalServerError, errcode.ErrInternal.Code)
}

func TestAdminPing_Unauthorized(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/ping", nil)
	assertStatusCode(t, w, body, http.StatusUnauthorized, errcode.ErrUnauthorized.Code)
}

// ── 管理员用户管理 ─────────────────────────────────────────────────────────────

func TestAdminCursorParameters(t *testing.T) {
	r, ts := newTestServer(t)
	const route = "/api/v1/admin/users/cursor"
	called := false
	ts.admin.cursorFn = func(_ context.Context, in adminservice.ListInput, cursor string, size int) (adminservice.CursorPage, error) {
		called = true
		if cursor != "next" || size != 100 || in.Status != "active" || in.Keyword != "needle" {
			t.Fatalf("unexpected params: %+v %q %d", in, cursor, size)
		}
		return adminservice.CursorPage{Items: []adminservice.UserItem{}}, nil
	}
	w, body := doJSON(t, r, http.MethodGet, route+"?page=2", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrBadRequest.Code)
	if called {
		t.Fatal("mixed pagination reached service")
	}
	w, body = doJSON(t, r, http.MethodGet, route+"?cursor=next&status=active&keyword=needle&page_size=500", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
	if !called {
		t.Fatal("cursor route was not used")
	}
}

func TestAdminListUsers_AsAdmin(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/users?page=1&page_size=10", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestAdminListUsers_AsUserForbidden(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodGet, "/api/v1/admin/users", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusForbidden, errcode.ErrForbidden.Code)
}

func TestAdminGetUser_NotFound(t *testing.T) {
	r, ts := newTestServer(t)
	ts.admin.getFn = func(context.Context, string) (*adminservice.UserItem, error) {
		return nil, domainerr.New(domainerr.CodeNotFound, "user not found")
	}
	w, body := doJSON(t, r, http.MethodGet,
		"/api/v1/admin/users/11111111-1111-1111-1111-111111111111", nil, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusNotFound, errcode.ErrNotFound.Code)
}

func TestAdminUpdateRole_Success(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPatch,
		"/api/v1/admin/users/11111111-1111-1111-1111-111111111111/role",
		gin.H{"role": "admin"}, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestAdminUpdateRole_InvalidRole(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPatch,
		"/api/v1/admin/users/11111111-1111-1111-1111-111111111111/role",
		gin.H{"role": "superuser"}, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestAdminSetStatus_Success(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPatch,
		"/api/v1/admin/users/11111111-1111-1111-1111-111111111111/status",
		gin.H{"status": "disabled"}, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestAdminSetStatus_InvalidStatus(t *testing.T) {
	r, _ := newTestServer(t)
	w, body := doJSON(t, r, http.MethodPatch,
		"/api/v1/admin/users/11111111-1111-1111-1111-111111111111/status",
		gin.H{"status": "frozen"}, authHeaders(repo.RoleAdmin)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestAdminSetStatus_CannotDisableSelf(t *testing.T) {
	r, ts := newTestServer(t)
	ts.admin.setStatusFn = func(_ context.Context, acting, target, status string) (*adminservice.UserItem, error) {
		if acting == target && status == repo.StatusDisabled {
			return nil, domainerr.New(domainerr.CodeCannotModifySelf, "cannot disable own account")
		}
		return &adminservice.UserItem{ID: target, Status: status}, nil
	}
	// authedUser = "user-1"，路径里的 id 也用 user-1 触发自我禁用拦截
	w, body := doJSON(t, r, http.MethodPatch,
		"/api/v1/admin/users/11111111-1111-1111-1111-111111111111/status",
		gin.H{"status": "disabled"}, "X-Test-UserID", "11111111-1111-1111-1111-111111111111", "X-Test-Role", repo.RoleAdmin)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrCannotModifySelf.Code)
}

// ── /metrics bearer token 保护 ────────────────────────────────────────────────

func newMetricsTestServer(t *testing.T, token string) *gin.Engine {
	t.Helper()
	ts := newTestServices()
	deps := &Deps{
		Cfg:     &config.Config{AppEnv: "test", CORSAllowOrigins: []string{"*"}, MetricsToken: token},
		Modules: newTestModules(ts, fakeAuthMiddleware, func(c *gin.Context) { c.Next() }),
		MetricsHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("# metrics ok\n"))
		}),
		ReadyChecks: []ReadyCheck{
			{Name: "noop", Check: func(context.Context) error { return nil }},
		},
	}
	r, err := NewRouter(deps)
	if err != nil {
		t.Fatalf("NewRouter() error = %v", err)
	}
	return r
}

func TestMetrics_RequiresBearerToken(t *testing.T) {
	r := newMetricsTestServer(t, "secret-token")

	// 无 token → 401
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("without token: status = %d, want 401", w.Code)
	}

	// 错误 token → 401
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", w.Code)
	}

	// 正确 token → 200，且确实执行到了被包裹的 metrics handler
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("correct token: status = %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "# metrics ok") {
		t.Fatalf("correct token: metrics handler not invoked, body = %q", w.Body.String())
	}
}

func TestMetrics_QueryTokenRejected(t *testing.T) {
	r := newMetricsTestServer(t, "secret-token")

	// query 参数传 token 不被接受（会随访问日志落盘）→ 401
	req := httptest.NewRequest(http.MethodGet, "/metrics?token=secret-token", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("query token: status = %d, want 401", w.Code)
	}
}

func TestMetrics_NoTokenConfigured(t *testing.T) {
	// token 为空时不启用 bearer auth（向后兼容开发环境）
	r := newMetricsTestServer(t, "")

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("no token configured: status = %d, want 200", w.Code)
	}
}

// TestAuthModule_AppliesAuthRateLimit 登录/注册/重置密码必须同时受分组公开限流与专用限流保护（任一缺失直接报错），
// 而 send-code 只走公开桶，不应占用更严的 auth 专用桶。
func TestAuthModule_AppliesAuthRateLimit(t *testing.T) {
	svc := &fakeAuthService{}
	pass := func(c *gin.Context) { c.Next() }

	if err := (AuthModule{Svc: svc, AuthRateLimit: pass}).Register(gin.New().Group("/api/v1")); err == nil {
		t.Fatal("expected Register to fail when PublicRateLimit is nil")
	}
	if err := (AuthModule{Svc: svc, PublicRateLimit: pass}).Register(gin.New().Group("/api/v1")); err == nil {
		t.Fatal("expected Register to fail when AuthRateLimit is nil")
	}

	blocked := func(c *gin.Context) { c.AbortWithStatus(http.StatusTooManyRequests) }
	r := gin.New()
	if err := (AuthModule{Svc: svc, PublicRateLimit: pass, AuthRateLimit: blocked}).Register(r.Group("/api/v1")); err != nil {
		t.Fatalf("register module: %v", err)
	}

	do := func(path string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w.Code
	}

	if code := do("/api/v1/auth/login"); code != http.StatusTooManyRequests {
		t.Fatalf("login must be blocked by auth limiter, got %d", code)
	}
	if code := do("/api/v1/auth/register"); code != http.StatusTooManyRequests {
		t.Fatalf("register must be blocked by auth limiter, got %d", code)
	}
	if code := do("/api/v1/auth/reset-password"); code != http.StatusTooManyRequests {
		t.Fatalf("reset-password must be blocked by auth limiter, got %d", code)
	}
	if code := do("/api/v1/auth/send-code"); code == http.StatusTooManyRequests {
		t.Fatal("send-code must not use the auth bucket")
	}
}

// TestResetPasswordHandler 覆盖 handler 的两类边界：跨字段校验直接 400 且不触达 service；
// service 错误码按既有映射落到 HTTP/业务码（验证码错误 400/10005、账号锁定 429/10010）。
func TestResetPasswordHandler(t *testing.T) {
	r, ts := newTestServer(t)

	called := false
	ts.auth.resetFn = func(context.Context, *authservice.ResetPasswordInput) (bool, error) {
		called = true
		return true, nil
	}
	w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/reset-password", map[string]any{
		"phone": "13800138000", "email": "dev@example.com",
		"code": "123456", "new_password": "Str0ng!Pass",
	})
	if w.Code != http.StatusBadRequest || body.Code != errcode.ErrBadRequest.Code {
		t.Fatalf("both identifiers: http=%d code=%d want 400/%d", w.Code, body.Code, errcode.ErrBadRequest.Code)
	}
	if called {
		t.Fatal("validation failure must not reach the service")
	}

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   int
	}{
		{"invalid code", domainerr.New(domainerr.CodeInvalidCode, "mismatch"), http.StatusBadRequest, errcode.ErrInvalidCode.Code},
		{"account locked", domainerr.New(domainerr.CodeAccountLocked, "locked"), http.StatusTooManyRequests, errcode.ErrAccountLocked.Code},
	}
	for _, tc := range cases {
		ts.auth.resetFn = func(context.Context, *authservice.ResetPasswordInput) (bool, error) { return false, tc.err }
		w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/reset-password", map[string]any{
			"phone": "13800138000", "code": "123456", "new_password": "Str0ng!Pass",
		})
		if w.Code != tc.wantStatus || body.Code != tc.wantCode {
			t.Errorf("%s: http=%d code=%d want %d/%d", tc.name, w.Code, body.Code, tc.wantStatus, tc.wantCode)
		}
	}

	var got *authservice.ResetPasswordInput
	ts.auth.resetFn = func(_ context.Context, in *authservice.ResetPasswordInput) (bool, error) {
		got = in
		return true, nil
	}
	w, body = doJSON(t, r, http.MethodPost, "/api/v1/auth/reset-password", map[string]any{
		"phone": "13800138000", "code": "123456", "new_password": "Str0ng!Pass",
	})
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("reset: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
	}
	if got == nil || got.Phone != "13800138000" || got.Code != "123456" || got.NewPassword != "Str0ng!Pass" {
		t.Errorf("service input = %+v, want phone/code/new_password forwarded", got)
	}
}

func TestResetPasswordHandler_ReportsRevocationStatus(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		r, ts := newTestServer(t)
		ts.auth.resetFn = func(context.Context, *authservice.ResetPasswordInput) (bool, error) { return revoked, nil }
		w, body := doJSON(t, r, http.MethodPost, "/api/v1/auth/reset-password", map[string]any{"phone": "13800138000", "code": "123456", "new_password": "Str0ng!Pass"})
		if w.Code != http.StatusOK || body.Code != 0 {
			t.Fatalf("http=%d code=%d", w.Code, body.Code)
		}
		var result struct {
			SessionsRevoked *bool `json:"sessions_revoked"`
		}
		if err := json.Unmarshal(body.Data, &result); err != nil {
			t.Fatal(err)
		}
		if result.SessionsRevoked == nil || *result.SessionsRevoked != revoked {
			t.Fatalf("data=%s want sessions_revoked=%v", body.Data, revoked)
		}
	}
}

// TestNewRouter_UsesInjectedLogger 验证路由与 5xx 兜底日志都使用 Deps.Logger，
// 不依赖全局 zap.L()，即使全局 logger 为 Nop 也能收到访问日志、告警与 failDomain 5xx 日志。
func TestNewRouter_UsesInjectedLogger(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	injected := zap.New(core)

	ts := newTestServices()
	ts.user.getProfileFn = func(context.Context, string) (*userservice.ProfileResult, error) {
		return nil, domainerr.New(domainerr.CodeInternal, "boom")
	}

	deps := &Deps{
		Cfg:     &config.Config{AppEnv: "production", CORSAllowOrigins: []string{"*"}},
		Logger:  injected,
		Modules: newTestModules(ts, fakeAuthMiddleware, func(c *gin.Context) { c.Next() }),
		ReadyChecks: []ReadyCheck{
			{Name: "noop", Check: func(context.Context) error { return nil }},
		},
	}

	r, err := NewRouter(deps)
	if err != nil {
		t.Fatalf("NewRouter() error = %v", err)
	}

	w, body := doJSON(t, r, http.MethodGet, "/api/v1/user/profile", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusInternalServerError, errcode.ErrInternal.Code)

	var sawTrustedProxyWarn, saw5xxError, sawAccessLog bool
	for _, entry := range logs.All() {
		switch {
		case entry.Level == zap.WarnLevel && strings.Contains(entry.Message, "trusted_proxies"):
			sawTrustedProxyWarn = true
		case entry.Level == zap.ErrorLevel && strings.Contains(entry.Message, "5xx"):
			saw5xxError = true
		case entry.Level == zap.InfoLevel && entry.ContextMap()["path"] == "/api/v1/user/profile":
			sawAccessLog = true
		}
	}
	if !sawTrustedProxyWarn {
		t.Errorf("expected trusted_proxies warning on Deps.Logger, got %+v", logs.All())
	}
	if !saw5xxError {
		t.Errorf("expected failDomain 5xx error log on Deps.Logger, got %+v", logs.All())
	}
	if !sawAccessLog {
		t.Errorf("expected ginzap access log on Deps.Logger, got %+v", logs.All())
	}

	// 未注入 Logger 时回退到 zap.NewNop()，不再读取全局 zap.L()（即使全局被替换也能隔离）。
	globalCore, globalLogs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(globalCore))
	defer undo()

	noLoggerDeps := &Deps{
		Cfg:     &config.Config{AppEnv: "production", CORSAllowOrigins: []string{"*"}},
		Modules: newTestModules(ts, fakeAuthMiddleware, func(c *gin.Context) { c.Next() }),
		ReadyChecks: []ReadyCheck{
			{Name: "noop", Check: func(context.Context) error { return nil }},
		},
	}
	rNoLogger, err := NewRouter(noLoggerDeps)
	if err != nil {
		t.Fatalf("NewRouter(nil Logger) error = %v", err)
	}
	w, body = doJSON(t, rNoLogger, http.MethodGet, "/api/v1/user/profile", nil, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusInternalServerError, errcode.ErrInternal.Code)
	if globalLogs.Len() != 0 {
		t.Errorf("expected no logs on global zap.L() when Deps.Logger is nil, got %+v", globalLogs.All())
	}
}
