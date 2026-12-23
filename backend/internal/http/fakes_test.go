package http

import (
	"context"

	"backend/internal/auth"
	adminservice "backend/internal/service/admin"
	authservice "backend/internal/service/auth"
	todoservice "backend/internal/service/todo"
	userservice "backend/internal/service/user"
	"backend/pkg/pagination"

	"github.com/gin-gonic/gin"
	// scaffold:service-imports
)

// newTestModules 用 ts 中的假 service 组装与生产一致的路由模块列表。
// 新增模块时这里同步追加一项，避免每个路由用例都重复拼装。
func newTestModules(
	ts *testServer,
	auth, rateLimit gin.HandlerFunc,
) []Module {
	noop := func(c *gin.Context) { c.Next() }
	return newTestModulesWithRateLimits(ts, auth, noop, rateLimit, rateLimit)
}

func newTestModulesWithRateLimits(
	ts *testServer,
	auth, publicRateLimit, authRateLimit, rateLimit gin.HandlerFunc,
) []Module {
	return []Module{
		AuthModule{Svc: ts.auth, PublicRateLimit: publicRateLimit, AuthRateLimit: authRateLimit},
		UserModule{Svc: ts.user, Auth: auth, RateLimit: rateLimit},
		TodoModule{Svc: ts.todo, Auth: auth, RateLimit: rateLimit},
		AdminModule{Svc: ts.admin, Auth: auth, RateLimit: rateLimit, RoleLookup: ts.admin.Authorize},
		// scaffold:test-modules
	}
}

// 以下 fake service 实现各自的 Service 接口，供 handler 集成测试使用。
// 每个方法用可选的函数字段覆写行为；未设置时返回一个合理的默认成功值。

// ── fakeAuthService ───────────────────────────────────────────────────────────

type fakeAuthService struct {
	loginFn    func(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error)
	registerFn func(ctx context.Context, in *authservice.RegisterInput) (*auth.LoginResult, error)
	sendCodeFn func(ctx context.Context, codeType, target, clientIP string) error
	resetFn    func(ctx context.Context, in *authservice.ResetPasswordInput) (bool, error)
	refreshFn  func(ctx context.Context, refreshToken string) (*auth.TokenPair, error)
	logoutFn   func(ctx context.Context, refreshToken string) error
}

var _ authservice.Service = (*fakeAuthService)(nil)

func defaultLoginResult() *auth.LoginResult {
	return &auth.LoginResult{
		Tokens: &auth.TokenPair{AccessToken: "access-token", RefreshToken: "refresh-token", ExpiresIn: 3600},
		User:   &auth.UserInfo{ID: "user-1", Nickname: "tester", Role: "user"},
	}
}

func (f *fakeAuthService) Login(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error) {
	if f.loginFn != nil {
		return f.loginFn(ctx, req)
	}
	return defaultLoginResult(), nil
}

func (f *fakeAuthService) Register(ctx context.Context, in *authservice.RegisterInput) (*auth.LoginResult, error) {
	if f.registerFn != nil {
		return f.registerFn(ctx, in)
	}
	return defaultLoginResult(), nil
}

func (f *fakeAuthService) SendCode(ctx context.Context, codeType, target, clientIP string) error {
	if f.sendCodeFn != nil {
		return f.sendCodeFn(ctx, codeType, target, clientIP)
	}
	return nil
}

func (f *fakeAuthService) ResetPassword(ctx context.Context, in *authservice.ResetPasswordInput) (bool, error) {
	if f.resetFn != nil {
		return f.resetFn(ctx, in)
	}
	return true, nil
}

func (f *fakeAuthService) Refresh(ctx context.Context, refreshToken string) (*auth.TokenPair, error) {
	if f.refreshFn != nil {
		return f.refreshFn(ctx, refreshToken)
	}
	return &auth.TokenPair{AccessToken: "access-token-2", RefreshToken: "refresh-token-2", ExpiresIn: 3600}, nil
}

func (f *fakeAuthService) Logout(ctx context.Context, refreshToken string) error {
	if f.logoutFn != nil {
		return f.logoutFn(ctx, refreshToken)
	}
	return nil
}

// ── fakeUserService ───────────────────────────────────────────────────────────

type fakeUserService struct {
	getProfileFn     func(ctx context.Context, userID string) (*userservice.ProfileResult, error)
	updateProfileFn  func(ctx context.Context, userID string, in *userservice.UpdateProfileInput) (*userservice.ProfileResult, error)
	changePasswordFn func(ctx context.Context, userID string, in *userservice.ChangePasswordInput) (bool, error)
}

var _ userservice.Service = (*fakeUserService)(nil)

func defaultProfile(userID string) *userservice.ProfileResult {
	return &userservice.ProfileResult{ID: userID, Nickname: "tester", Role: "user"}
}

func (f *fakeUserService) GetProfile(ctx context.Context, userID string) (*userservice.ProfileResult, error) {
	if f.getProfileFn != nil {
		return f.getProfileFn(ctx, userID)
	}
	return defaultProfile(userID), nil
}

func (f *fakeUserService) UpdateProfile(ctx context.Context, userID string, in *userservice.UpdateProfileInput) (*userservice.ProfileResult, error) {
	if f.updateProfileFn != nil {
		return f.updateProfileFn(ctx, userID, in)
	}
	p := defaultProfile(userID)
	if in.Nickname != nil {
		p.Nickname = *in.Nickname
	}
	if in.Avatar != nil {
		p.Avatar = *in.Avatar
	}
	return p, nil
}

func (f *fakeUserService) ChangePassword(ctx context.Context, userID string, in *userservice.ChangePasswordInput) (bool, error) {
	if f.changePasswordFn != nil {
		return f.changePasswordFn(ctx, userID, in)
	}
	return true, nil
}

// ── fakeAdminService ──────────────────────────────────────────────────────────

type fakeAdminService struct {
	cursorFn     func(context.Context, adminservice.ListInput, string, int) (adminservice.CursorPage, error)
	listFn       func(ctx context.Context, in adminservice.ListInput, page pagination.Query) (pagination.List[adminservice.UserItem], error)
	getFn        func(ctx context.Context, userID string) (*adminservice.UserItem, error)
	updateRoleFn func(ctx context.Context, actingUserID, targetUserID, role string) (*adminservice.UserItem, error)
	setStatusFn  func(ctx context.Context, actingUserID, targetUserID, status string) (*adminservice.UserItem, error)
	authorizeFn  func(ctx context.Context, userID string) (string, error)
}

var _ adminservice.Service = (*fakeAdminService)(nil)

func (f *fakeAdminService) ListUsers(ctx context.Context, in adminservice.ListInput, page pagination.Query) (pagination.List[adminservice.UserItem], error) {
	if f.listFn != nil {
		return f.listFn(ctx, in, page)
	}
	return pagination.List[adminservice.UserItem]{Items: []adminservice.UserItem{}, Total: 0}, nil
}

func (f *fakeAdminService) ListUsersByCursor(ctx context.Context, in adminservice.ListInput, cursor string, size int) (adminservice.CursorPage, error) {
	if f.cursorFn != nil {
		return f.cursorFn(ctx, in, cursor, size)
	}
	return adminservice.CursorPage{Items: []adminservice.UserItem{}}, nil
}

func (f *fakeAdminService) GetUser(ctx context.Context, userID string) (*adminservice.UserItem, error) {
	if f.getFn != nil {
		return f.getFn(ctx, userID)
	}
	return &adminservice.UserItem{ID: userID, Nickname: "tester", Role: "user", Status: "active"}, nil
}

func (f *fakeAdminService) UpdateRole(ctx context.Context, actingUserID, targetUserID, role string) (*adminservice.UserItem, error) {
	if f.updateRoleFn != nil {
		return f.updateRoleFn(ctx, actingUserID, targetUserID, role)
	}
	return &adminservice.UserItem{ID: targetUserID, Role: role, Status: "active"}, nil
}

func (f *fakeAdminService) SetStatus(ctx context.Context, actingUserID, targetUserID, status string) (*adminservice.UserItem, error) {
	if f.setStatusFn != nil {
		return f.setStatusFn(ctx, actingUserID, targetUserID, status)
	}
	return &adminservice.UserItem{ID: targetUserID, Role: "user", Status: status}, nil
}

// Authorize 默认返回 admin：绝大多数路由用例只关心「有权限时能通」。
// 需要模拟降权/禁用时用 authorizeFn 覆写（见 TestAdminRoute_RejectsStaleRoleToken）。
func (f *fakeAdminService) Authorize(ctx context.Context, userID string) (string, error) {
	if f.authorizeFn != nil {
		return f.authorizeFn(ctx, userID)
	}
	return "admin", nil
}

// ── fakeTodoService ───────────────────────────────────────────────────────────

type fakeTodoService struct {
	cursorFn func(context.Context, string, string, int) (pagination.CursorPage[todoservice.Item], error)
	listFn   func(ctx context.Context, userID string, page pagination.Query) (pagination.List[todoservice.Item], error)
	getFn    func(ctx context.Context, userID, todoID string) (*todoservice.Item, error)
	createFn func(ctx context.Context, userID string, in *todoservice.CreateInput) (*todoservice.Item, error)
	updateFn func(ctx context.Context, userID, todoID string, in *todoservice.UpdateInput) (*todoservice.Item, error)
	deleteFn func(ctx context.Context, userID, todoID string) error
}

var _ todoservice.Service = (*fakeTodoService)(nil)

func (f *fakeTodoService) List(ctx context.Context, userID string, page pagination.Query) (pagination.List[todoservice.Item], error) {
	if f.listFn != nil {
		return f.listFn(ctx, userID, page)
	}
	return pagination.List[todoservice.Item]{Items: []todoservice.Item{}, Total: 0}, nil
}

func (f *fakeTodoService) ListByCursor(ctx context.Context, userID, token string, limit int) (pagination.CursorPage[todoservice.Item], error) {
	if f.cursorFn != nil {
		return f.cursorFn(ctx, userID, token, limit)
	}
	return pagination.CursorPage[todoservice.Item]{Items: []todoservice.Item{}}, nil
}

func (f *fakeTodoService) Get(ctx context.Context, userID, todoID string) (*todoservice.Item, error) {
	if f.getFn != nil {
		return f.getFn(ctx, userID, todoID)
	}
	return &todoservice.Item{ID: todoID, Title: "demo"}, nil
}

func (f *fakeTodoService) Create(ctx context.Context, userID string, in *todoservice.CreateInput) (*todoservice.Item, error) {
	if f.createFn != nil {
		return f.createFn(ctx, userID, in)
	}
	return &todoservice.Item{ID: "todo-1", Title: in.Title}, nil
}

func (f *fakeTodoService) Update(ctx context.Context, userID, todoID string, in *todoservice.UpdateInput) (*todoservice.Item, error) {
	if f.updateFn != nil {
		return f.updateFn(ctx, userID, todoID, in)
	}
	item := &todoservice.Item{ID: todoID, Title: "demo"}
	if in.Title != nil {
		item.Title = *in.Title
	}
	if in.Done != nil {
		item.Done = *in.Done
	}
	return item, nil
}

func (f *fakeTodoService) Delete(ctx context.Context, userID, todoID string) error {
	if f.deleteFn != nil {
		return f.deleteFn(ctx, userID, todoID)
	}
	return nil
}
