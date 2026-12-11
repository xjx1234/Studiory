package authservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"backend/internal/auth"
	"backend/internal/oauth"
	"backend/internal/repo"
	baseservice "backend/internal/service"
	"backend/internal/service/domainerr"
	"backend/pkg/strutil"

	"go.uber.org/zap"
)

func (s *AuthServiceImpl) Login(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error) {
	switch req.GrantType {
	case auth.GrantTypePassword:
		return s.loginWithPassword(ctx, req)
	case auth.GrantTypeSMSCode:
		return s.loginWithCode(ctx, "sms", req.Phone, req.Code)
	case auth.GrantTypeEmailCode:
		return s.loginWithCode(ctx, "email", req.Email, req.Code)
	case auth.GrantTypeOAuth:
		return s.loginWithOAuth(ctx, req)
	default:
		return nil, domainerr.New(domainerr.CodeUnsupportedGrant, "unsupported grant type")
	}
}

// LoginFailureFloor 是密码登录失败响应的目标总耗时（固定填充，不含随机抖动）。
//
// 为什么需要：dummy hash 与真实 hash 都是 cost 12 时，三条失败分支的计算量已经一致；
// 但存量用户的 hash 可能还是 cost 10（升级发生在成功登录时），「存量账号 + 密码错」
// 会比「账号不存在」少约 3/4 次 bcrypt，耗时差 150–300ms，足以单次请求判断账号是否存在。
// 因此把三条失败分支都补齐到同一个固定预算。
//
// 取值推导：生产最慢机型（2 vCPU 共享型）上 cost 12 一次比较的上界约 600–800ms，
// 加上一次用户查询、两次 Redis 往返（约 50ms）与调度抖动，再留约 50% 余量，取 1200ms。
//
// 不变量：T 必须大于「最慢生产机型上目标 cost 的一次 bcrypt + DB/Redis + 调度抖动」。
// 换机型、调高 auth.PasswordHashCost、或更换哈希算法都必须重新校准 T，
// 否则填充会被真实计算“穿透”，时序差异重新暴露（只在日志里可见，见 padLoginFailure）。
const LoginFailureFloor = 1200 * time.Millisecond

// loginFailureFloorDefault 是 New 的默认填充预算。
// 测试在 TestMain 里置零，避免每个失败用例真实等待；验证填充的用例显式注入。
var loginFailureFloorDefault = LoginFailureFloor

// sleepCtx 睡眠 d，但允许请求 ctx 提前结束：客户端断开后不必再陪睡。
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// padLoginFailure 把一次密码登录失败的总耗时补齐到 loginFailureFloor。
// 成功路径不填充：响应码与内容已经能区分成功/失败，填充只会无谓增加延迟。
func (s *AuthServiceImpl) padLoginFailure(ctx context.Context, start time.Time) {
	if s.loginFailureFloor <= 0 {
		return
	}
	elapsed := s.loginNow().Sub(start)
	remaining := s.loginFailureFloor - elapsed
	if remaining <= 0 {
		// 预算已被真实计算穿透：说明 T 对当前机型/配置不再保守，需要重新校准。
		if s.Logger != nil {
			s.Logger.Warn("login failure latency exceeded floor",
				zap.Duration("floor", s.loginFailureFloor),
				zap.Duration("elapsed", elapsed),
			)
		}
		return
	}
	s.loginSleep(ctx, remaining)
}

func (s *AuthServiceImpl) loginWithPassword(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error) {
	account := loginAccountID(req.Phone, req.Email, req.Account)
	start := s.loginNow()

	// 检查账号是否处于锁定状态
	if s.isLoginLocked(ctx, account) {
		return nil, domainerr.New(domainerr.CodeAccountLocked, "account temporarily locked")
	}

	user, svcErr := s.findUserByAccount(ctx, req.Phone, req.Email, req.Account)
	if svcErr != nil && !domainerr.IsCode(svcErr, domainerr.CodeInvalidCredentials) {
		return nil, svcErr
	}

	// 账号不存在时也完整跑一次 bcrypt（dummy hash）：否则「查不到」比「密码错」少一次
	// cost 12 的比较（约 200–400ms），单次请求就能用来枚举账号。
	// 用户存在但没有密码（纯 OAuth 账号）同样走 dummy，三种失败分支计算量一致。
	// 存量低 cost hash 更快的情况由 padLoginFailure 统一补齐到固定预算。
	var hash string
	if user != nil && user.PasswordHash != nil {
		hash = *user.PasswordHash
	}
	if !verifyPassword(hash, req.Password) {
		// 查不到账号同样记失败：不存在的账号也会触发锁定，429 因此不泄露存在性。
		s.recordLoginFail(ctx, account)
		s.padLoginFailure(ctx, start)
		if svcErr != nil {
			return nil, svcErr
		}
		return nil, domainerr.New(domainerr.CodeInvalidCredentials, "invalid credentials")
	}

	// 登录成功，清除失败计数；顺手把低 cost 的旧 hash 升级（失败不影响本次登录）。
	s.clearLoginFail(ctx, account)
	s.upgradePasswordHash(ctx, user, req.Password)
	return s.issueResult(ctx, user)
}

func (s *AuthServiceImpl) loginWithCode(ctx context.Context, codeType, target, code string) (*auth.LoginResult, error) {
	// 归一化后才是「同一个账号」：验证码键、防暴力锁定键与用户查找共用这一个形式。
	target = canonicalTarget(codeType, target)
	if target == "" || code == "" {
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "target and code are required")
	}

	// 验证码登录同样纳入防暴力破解：复用密码登录的锁定机制，
	// 防止 6 位数字码被分布式爆破。
	account := loginAccountID(
		condStr(codeType == "sms", target, ""),
		condStr(codeType == "email", target, ""),
		"",
	)
	if s.isLoginLocked(ctx, account) {
		return nil, domainerr.New(domainerr.CodeAccountLocked, "account temporarily locked")
	}

	valid, codeErr := s.verifyCode(ctx, codeType, target, code)
	if codeErr != nil {
		return nil, codeErr
	}
	if !valid {
		s.recordLoginFail(ctx, account)
		return nil, domainerr.New(domainerr.CodeInvalidCode, "verification code mismatch")
	}

	var (
		user *repo.User
		err  error
	)
	if codeType == "sms" {
		user, err = s.users.GetByPhone(ctx, target)
	} else {
		user, err = s.users.GetByEmail(ctx, target)
	}
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, domainerr.Wrap(domainerr.CodeLoginUserNotFound, "login user not found", err)
		}
		s.LogInternal(ctx, "loginWithCode lookup user", err, baseservice.TargetField(target))
		return nil, domainerr.Wrap(domainerr.CodeInternal, "login with code: lookup user", err)
	}

	// 验证码校验通过且用户存在，清除失败计数
	s.clearLoginFail(ctx, account)
	return s.issueResult(ctx, user)
}

// condStr 按条件返回 a 或 b，简化内联三元表达式。
func condStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func (s *AuthServiceImpl) loginWithOAuth(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error) {
	if s.oauth == nil {
		return nil, domainerr.New(domainerr.CodeInternal, "oauth repo not configured")
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "provider is required")
	}
	if !s.isAllowedOAuthProvider(provider) {
		return nil, domainerr.New(domainerr.CodeUnsupportedGrant, "unsupported oauth provider")
	}

	openID, nickname, err := s.resolveOAuthIdentity(ctx, provider, req)
	if err != nil {
		if errors.Is(err, oauth.ErrInvalidToken) {
			return nil, domainerr.Wrap(domainerr.CodeInvalidToken, "oauth token invalid", err)
		}
		if errors.Is(err, oauth.ErrNoProvider) || errors.Is(err, oauth.ErrNotConfigured) {
			return nil, domainerr.Wrap(domainerr.CodeUnsupportedGrant, "oauth provider unavailable", err)
		}
		s.LogInternal(ctx, "loginWithOAuth verify token", err, zap.String("provider", provider))
		return nil, domainerr.Wrap(domainerr.CodeInternal, "oauth verify token", err)
	}
	if openID == "" {
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "empty open id")
	}

	user, lookupErr := s.oauth.GetUserByOAuth(ctx, provider, openID)
	if lookupErr == nil {
		return s.issueResult(ctx, user)
	}
	if !errors.Is(lookupErr, repo.ErrNotFound) {
		s.LogInternal(ctx, "loginWithOAuth lookup user", lookupErr,
			zap.String("provider", provider),
			baseservice.TargetField(openID),
		)
		return nil, domainerr.Wrap(domainerr.CodeInternal, "oauth lookup user", lookupErr)
	}

	if nickname == "" {
		nickname = oauthDefaultNickname(provider, openID)
	}
	created, createErr := s.createOAuthUser(ctx, nickname, provider, openID)
	if createErr != nil {
		s.LogInternal(ctx, "loginWithOAuth create user", createErr,
			zap.String("provider", provider),
			baseservice.TargetField(openID),
		)
		return nil, domainerr.Wrap(domainerr.CodeInternal, "oauth create user", createErr)
	}

	return s.issueResult(ctx, created)
}

func (s *AuthServiceImpl) resolveOAuthIdentity(ctx context.Context, provider string, req *auth.LoginRequest) (openID, nickname string, err error) {
	verifyReq := oauth.VerifyRequest{
		Provider:    provider,
		AccessToken: strings.TrimSpace(req.AccessToken),
		IDToken:     strings.TrimSpace(req.IDToken),
		OpenID:      strings.TrimSpace(req.OpenID),
	}

	if s.oauthVerifier != nil {
		identity, verifyErr := s.oauthVerifier.Verify(ctx, verifyReq)
		if verifyErr != nil {
			return "", "", verifyErr
		}
		return identity.OpenID, identity.Nickname, nil
	}

	// 未注入 Verifier 时兼容旧测试：仅 dev_mode + open_id 直传。
	if s.oauthDevMode && verifyReq.OpenID != "" && verifyReq.AccessToken == "" && verifyReq.IDToken == "" {
		return verifyReq.OpenID, "", nil
	}
	return "", "", oauth.ErrNoProvider
}

func (s *AuthServiceImpl) createOAuthUser(ctx context.Context, nickname, provider, openID string) (*repo.User, error) {
	createAndBind := func(users repo.UserRepo, oauthRepo repo.OAuthRepo) (*repo.User, error) {
		created, err := users.Create(ctx, &repo.CreateUserParams{
			Nickname: nickname,
			Role:     repo.RoleUser,
		})
		if err != nil {
			return nil, err
		}
		if _, err := oauthRepo.CreateOAuth(ctx, created.ID, provider, openID); err != nil {
			return nil, err
		}
		return created, nil
	}

	if s.oauthTx != nil {
		var created *repo.User
		txErr := s.oauthTx.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauthRepo repo.OAuthRepo) error {
			u, err := createAndBind(users, oauthRepo)
			if err != nil {
				return err
			}
			created = u
			return nil
		})
		if txErr == nil {
			return created, nil
		}
		// 并发注册时可能已被其他请求绑定，回查一次。
		if !errors.Is(txErr, repo.ErrAlreadyExists) {
			return nil, txErr
		}
		existing, lookupErr := s.oauth.GetUserByOAuth(ctx, provider, openID)
		if lookupErr != nil {
			return nil, txErr
		}
		return existing, nil
	}

	created, createErr := createAndBind(s.users, s.oauth)
	if createErr == nil {
		return created, nil
	}
	if !errors.Is(createErr, repo.ErrAlreadyExists) {
		return nil, createErr
	}
	existing, lookupErr := s.oauth.GetUserByOAuth(ctx, provider, openID)
	if lookupErr != nil {
		return nil, createErr
	}
	return existing, nil
}

func (s *AuthServiceImpl) isAllowedOAuthProvider(provider string) bool {
	_, ok := s.oauthProviders[provider]
	return ok
}

func oauthDefaultNickname(provider, openID string) string {
	suffix := openID
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	return fmt.Sprintf("%s_%s", provider, suffix)
}

// findUserByAccount 按优先级查找用户：phone → email → account（自动识别）。
func (s *AuthServiceImpl) findUserByAccount(ctx context.Context, phone, email, account string) (*repo.User, error) {
	var (
		user *repo.User
		err  error
	)

	// 与注册写入、验证码键、锁定键用同一套归一化形式，否则同一个账号在这三条链路里
	// 有三种表示：注册存 "Alice@x.com"、登录查 "alice@x.com" 就查不到人了。
	phone = strutil.NormalizePhone(phone)
	email = strutil.NormalizeEmail(email)
	account = strutil.NormalizeAccount(account)

	switch {
	case phone != "":
		user, err = s.users.GetByPhone(ctx, phone)
	case email != "":
		user, err = s.users.GetByEmail(ctx, email)
	case account != "":
		// account 字段同时支持手机号和邮箱
		if strutil.LooksLikePhone(account) {
			user, err = s.users.GetByPhone(ctx, account)
		} else {
			user, err = s.users.GetByEmail(ctx, account)
		}
	default:
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "phone, email or account is required")
	}

	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, domainerr.Wrap(domainerr.CodeInvalidCredentials, "account not found", err)
		}
		s.LogInternal(ctx, "findUserByAccount lookup user", err,
			baseservice.TargetField(strutil.FirstNonEmpty(phone, email, account)),
		)
		return nil, domainerr.Wrap(domainerr.CodeInternal, "find user by account", err)
	}

	return user, nil
}
