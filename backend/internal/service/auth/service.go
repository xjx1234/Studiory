// Package authservice 实现认证业务：登录（密码/验证码/OAuth）、注册、验证码下发、
// Token 刷新与登出。具体流程按文件拆分：
//
//   - login.go       登录（密码/短信/邮箱验证码/OAuth）
//   - register.go    注册（密码/验证码）
//   - sendcode.go    验证码生成与下发
//   - token.go       Token 刷新、登出、登录成功后颁发 Token
//   - brute_force.go 登录暴力破解防护
package authservice

import (
	"context"
	"strings"
	"time"

	"backend/internal/auth"
	"backend/internal/oauth"
	"backend/internal/repo"
	"backend/internal/revocation"
	"backend/internal/sender"
	baseservice "backend/internal/service"
	"backend/internal/session"

	"go.uber.org/zap"
)

// Service 定义认证业务入口。
//
// 错误一律返回 domainerr（Code + cause），不感知 HTTP 状态码与 i18n；
// 映射集中在 internal/http/errors.go（ADR 0004）。
type Service interface {
	Login(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error)
	Register(ctx context.Context, input *RegisterInput) (*auth.LoginResult, error)
	// SendCode 下发验证码。clientIP 用于按 IP 的日配额；为空时跳过该维度（测试/本地调试）。
	SendCode(ctx context.Context, codeType, target, clientIP string) error
	// ResetPassword 通过一次性验证码重设密码并持久化吊销任务。
	// bool 表示吊销是否已完成；false,nil 表示密码已生效，后台将自动补偿。
	ResetPassword(ctx context.Context, in *ResetPasswordInput) (bool, error)
	Refresh(ctx context.Context, refreshToken string) (*auth.TokenPair, error)
	Logout(ctx context.Context, refreshToken string) error
}

// CodeSendObserver 记录验证码下发结果，用于指标与告警（由 metrics 包实现）。
type CodeSendObserver interface {
	ObserveCodeSend(channel, outcome string)
	// ObserveCodeCleanup 记录一次「下发失败后清理冷却/验证码键」的结果（ok / error）。
	// 清理失败意味着冷却键会留满 60 秒、验证码键留满 5 分钟，用户端表现为被限流或收不到码，
	// 必须能被看见，不能再被 `_ =` 吞掉。
	ObserveCodeCleanup(channel, result string)
}

// RefreshReplayObserver 记录 refresh token 重放检测的处置结果（由 metrics 包实现）。
// result 取值：revoked（已吊销整族会话）/ revoke_failed（吊销失败，会话可能续存，需人工排查）/
// no_session（token 无 sid 或未启用会话存储，仅拒绝本次刷新）。
type RefreshReplayObserver interface {
	ObserveRefreshReplay(result string)
}

// AuthServiceImpl 持有 repo 与 redis，实现业务逻辑。
type AuthServiceImpl struct {
	passwords revocation.PasswordUpdater
	baseservice.LogSupport

	users                 repo.UserRepo
	oauth                 repo.OAuthRepo
	oauthTx               repo.UserOAuthTxRunner
	tokens                *auth.TokenIssuer
	cache                 CacheStore
	sessions              *session.Store
	codeSender            sender.Sender
	codePrefix            string
	allowMockCodeFallback bool
	oauthVerifier         oauth.Verifier
	oauthDevMode          bool
	oauthProviders        map[string]struct{}
	failOpen              bool // Redis故障时鉴权策略：true=放行（可用性优先）；false=拒绝（安全性优先）

	// codeChannels 允许下发的渠道白名单；nil = 不限制（未注入时的兼容行为）。
	codeChannels map[string]struct{}
	// codeDailyLimitPerTarget / codeDailyLimitPerIP 是滚动 24 小时配额；<=0 表示关闭。
	codeDailyLimitPerTarget int
	codeDailyLimitPerIP     int
	// codeMaxAttempts 是单个验证码允许的错误次数；达到后验证码作废，需重新下发。
	// <=0 表示关闭该维度（仅建议测试/本地）。
	codeMaxAttempts int
	codeObserver    CodeSendObserver
	// replayObserver 记录 refresh token 重放处置结果；nil 时静默跳过。
	replayObserver RefreshReplayObserver

	// requireCodeForPasswordRegister 密码注册是否必须带一次性验证码（证明手机号/邮箱归属）。
	// 默认 true；关闭只适合无公网注册入口的开发/内网部署，production 由配置校验强制为 true。
	requireCodeForPasswordRegister bool

	// loginFailureFloor 是密码登录失败响应的目标总耗时，<=0 表示关闭填充（测试用）。
	// 见 LoginFailureFloor 的推导与不变量。
	loginFailureFloor time.Duration
	// loginNow / loginSleep 是时间接缝：测试注入可控时钟与记录型 sleeper，
	// 生产用 time.Now / sleepCtx。这样「等时填充」的断言不依赖真实时间。
	loginNow   func() time.Time
	loginSleep func(context.Context, time.Duration)
}

type Option func(*AuthServiceImpl)

// New 创建 AuthService，需注入 UserRepo 和 CacheStore。
func New(users repo.UserRepo, cache CacheStore, opts ...Option) Service {
	s := &AuthServiceImpl{
		users:                 users,
		cache:                 cache,
		codePrefix:            "app",
		allowMockCodeFallback: false,
		oauthDevMode:          false,
		oauthProviders:        defaultOAuthProviderSet(),
		failOpen:              true, // 默认 fail-open（可用性优先）

		requireCodeForPasswordRegister: true, // 默认要求验证码，安全优先
		codeMaxAttempts:                3,    // 单码错误 3 次即作废

		loginFailureFloor: loginFailureFloorDefault,
		loginNow:          time.Now,
		loginSleep:        sleepCtx,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func defaultOAuthProviderSet() map[string]struct{} {
	set := make(map[string]struct{}, len(DefaultOAuthProviders))
	for _, p := range DefaultOAuthProviders {
		set[p] = struct{}{}
	}
	return set
}

func WithCodePrefix(prefix string) Option {
	return func(s *AuthServiceImpl) {
		if prefix != "" {
			s.codePrefix = prefix
		}
	}
}

func WithMockCodeFallback(enabled bool) Option {
	return func(s *AuthServiceImpl) {
		s.allowMockCodeFallback = enabled
	}
}

// WithRequireCodeForPasswordRegister 控制「密码注册是否必须先通过一次性验证码」。
// true（默认）：注册即证明持有该手机号/邮箱，同时消除 /register 的账号存在性枚举 oracle；
// false：保留纯账号+密码注册的旧行为，仅适合不对公网开放注册的部署，生产启动校验会拒绝。
func WithRequireCodeForPasswordRegister(enabled bool) Option {
	return func(s *AuthServiceImpl) {
		s.requireCodeForPasswordRegister = enabled
	}
}

// WithCodeSender 注入验证码下发器（多服务商路由）。
// 未注入时 SendCode 仅写入 Redis 而不真正下发（兼容无下发渠道的本地调试）。
func WithCodeSender(snd sender.Sender) Option {
	return func(s *AuthServiceImpl) {
		s.codeSender = snd
	}
}

// WithCodeChannels 设置允许下发的渠道白名单（sms/email）。
// 传入空表示不限制——只应在测试中依赖该行为，生产装配总会传入非空集合。
func WithCodeChannels(channels []string) Option {
	return func(s *AuthServiceImpl) {
		if len(channels) == 0 {
			return
		}
		set := make(map[string]struct{}, len(channels))
		for _, ch := range channels {
			ch = strings.ToLower(strings.TrimSpace(ch))
			if ch != "" {
				set[ch] = struct{}{}
			}
		}
		s.codeChannels = set
	}
}

// WithCodeQuota 设置验证码下发的滚动 24 小时上限；<=0 表示关闭该维度。
// 两个维度都在同一个 Lua 脚本里判断，避免并发请求同时通过配额检查。
func WithCodeQuota(perTarget, perIP int) Option {
	return func(s *AuthServiceImpl) {
		s.codeDailyLimitPerTarget = perTarget
		s.codeDailyLimitPerIP = perIP
	}
}

// WithCodeMaxAttempts 设置单个验证码允许的错误尝试次数（key 维度）。
// 达到上限后验证码立即作废、必须重新下发；<=0 关闭该限制（仅建议测试/本地）。
func WithCodeMaxAttempts(attempts int) Option {
	return func(s *AuthServiceImpl) {
		s.codeMaxAttempts = attempts
	}
}

// WithCodeSendObserver 注入下发结果观察者（指标）。
func WithCodeSendObserver(observer CodeSendObserver) Option {
	return func(s *AuthServiceImpl) {
		s.codeObserver = observer
	}
}

// WithRefreshReplayObserver 注入刷新令牌重放观察者（指标）。
func WithRefreshReplayObserver(observer RefreshReplayObserver) Option {
	return func(s *AuthServiceImpl) {
		s.replayObserver = observer
	}
}

func WithOAuthRepo(oauth repo.OAuthRepo) Option {
	return func(s *AuthServiceImpl) {
		s.oauth = oauth
	}
}

func WithUserOAuthTxRunner(runner repo.UserOAuthTxRunner) Option {
	return func(s *AuthServiceImpl) {
		s.oauthTx = runner
	}
}

func WithLogger(logger *zap.Logger) Option {
	return func(s *AuthServiceImpl) {
		s.SetLogger(logger)
	}
}

func WithTokenIssuer(issuer *auth.TokenIssuer) Option {
	return func(s *AuthServiceImpl) {
		s.tokens = issuer
	}
}

// WithSessionStore 注入会话存储（多/单设备 session 管理）。
func WithSessionStore(store *session.Store) Option {
	return func(s *AuthServiceImpl) {
		s.sessions = store
	}
}

func WithOAuthDevMode(enabled bool) Option {
	return func(s *AuthServiceImpl) {
		s.oauthDevMode = enabled
	}
}

func WithOAuthProviders(providers []string) Option {
	return func(s *AuthServiceImpl) {
		if len(providers) == 0 {
			return
		}
		set := make(map[string]struct{}, len(providers))
		for _, p := range providers {
			p = strings.ToLower(strings.TrimSpace(p))
			if p != "" {
				set[p] = struct{}{}
			}
		}
		s.oauthProviders = set
	}
}

// WithOAuthVerifier 注入第三方登录 token 校验器（多平台路由）。
func WithOAuthVerifier(v oauth.Verifier) Option {
	return func(s *AuthServiceImpl) {
		s.oauthVerifier = v
	}
}

// WithRedisFailOpen 设置 Redis 故障时的鉴权降级策略。
// true=放行（可用性优先，默认）；false=拒绝（安全性优先）。
func WithRedisFailOpen(failOpen bool) Option {
	return func(s *AuthServiceImpl) {
		s.failOpen = failOpen
	}
}

// WithPasswordUpdater 注入密码与吊销任务同事务写入组件，重置密码必需。
func WithPasswordUpdater(w revocation.PasswordUpdater) Option {
	return func(s *AuthServiceImpl) { s.passwords = w }
}
