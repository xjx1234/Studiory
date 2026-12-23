package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"backend/internal/auth"
	"backend/internal/buildinfo"
	"backend/internal/config"
	internalhttp "backend/internal/http"
	"backend/internal/http/middleware"
	"backend/internal/metrics"
	"backend/internal/oauth"
	"backend/internal/repo"
	storagefactory "backend/internal/repo/factory"
	"backend/internal/revocation"
	"backend/internal/sender"
	adminservice "backend/internal/service/admin"
	authservice "backend/internal/service/auth"
	todoservice "backend/internal/service/todo"
	userservice "backend/internal/service/user"
	"backend/internal/session"
	"backend/internal/store"
	"backend/internal/telemetry"
	pkgvalidator "backend/pkg/validator"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	// scaffold:service-imports
)

// compensatorShutdownWait 是 Close 等待补偿循环退出的上限。
// 取值小于 service/server 的停机预算：超时后只剩一条告警，不能阻塞进程退出。
const compensatorShutdownWait = 5 * time.Second

// App 是进程内的应用容器，负责持有所有需要关闭的资源。
type App struct {
	Cfg    *config.Config
	Logger *zap.Logger

	SQLDB *sql.DB
	Redis redis.UniversalClient

	Store repo.Storage

	// Telemetry 持有 OTel provider；关闭态下为零值，所有适配器 no-op。
	Telemetry *telemetry.Telemetry

	HTTP   *internalhttp.Deps
	Router *gin.Engine
	Server *http.Server

	// cancelReconcile 停止会话吊销补偿循环；零值 App 允许为 nil。
	cancelReconcile context.CancelFunc
	// reconcileDone 在补偿循环真正退出后关闭；Close 必须先等它再关 DB/Redis。
	reconcileDone <-chan struct{}
}

// New 装配整个应用：初始化追踪 → 连接 PG/Redis → 创建 Repo → 创建 Service → 构建路由。
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (_ *App, err error) {
	pkgvalidator.Init()
	if cfg.IsProd() {
		gin.SetMode(gin.ReleaseMode)
	}

	// 必须先于 DB/Redis/路由装配：otelgin 等默认读取全局 TracerProvider/Propagator。
	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Enabled:        cfg.TracingEnabled,
		ServiceName:    cfg.TracingServiceName,
		ServiceVersion: buildinfo.Version,
		Environment:    cfg.AppEnv,
		Endpoint:       cfg.TracingEndpoint,
		Insecure:       cfg.TracingInsecure,
		SampleRatio:    cfg.TracingSampleRatio,
		Logger:         logger,
	})
	if err != nil {
		return nil, err
	}
	// 启动中途失败时释放 provider 的批处理 goroutine；成功路径由 App.Close 关闭。
	defer func() {
		if err != nil {
			flushCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = tel.Shutdown(flushCtx)
		}
	}()

	tokenIssuer, err := buildTokenIssuer(cfg)
	if err != nil {
		return nil, err
	}

	opened, err := storagefactory.Open(ctx, storagefactory.Options{
		Driver:           cfg.DBDriver,
		DatabaseURL:      cfg.DatabaseURL,
		MaxConns:         cfg.DBMaxConns,
		MinConns:         cfg.DBMinConns,
		ConnMaxIdleTime:  cfg.DBMaxConnIdle,
		ConnMaxLifetime:  cfg.DBMaxConnLife,
		StatementTimeout: cfg.DBStatementTimeout,
		TracerProvider:   tel.TracerProvider(),
	}, logger)
	if err != nil {
		return nil, err
	}
	storage := opened.Storage
	sqlDB := opened.SQLDB

	rdb, err := store.NewRedis(ctx, cfg.RedisURL, store.RedisOptions{
		PoolSize:     cfg.RedisPoolSize,
		ReadTimeout:  cfg.RedisReadTimeout,
		WriteTimeout: cfg.RedisWriteTimeout,
	}, logger)
	if err != nil {
		storage.Close()
		return nil, err
	}
	if err = tel.InstrumentRedis(rdb); err != nil {
		storage.Close()
		_ = rdb.Close()
		return nil, err
	}

	sessionStore := session.NewStore(rdb, cfg.RedisKeyPrefix, cfg.AuthMultiDeviceEnabled, tokenIssuer.RefreshTokenTTL(), cfg.AuthRedisFailOpen)

	// 吊销组件与补偿器：权限变更的吊销写在 Redis，与管理事务不在同一存储，
	// 因此「提交后立即吊销 + outbox 持久化重试」两段式完成（ADR 0006）。
	revoker := revocation.NewRevoker(sessionStore, rdb, cfg.RedisKeyPrefix, tokenIssuer.AccessTokenTTL())

	// 可观测：装配 Prometheus 指标（在 app 层注册 collector，保持 handler 不碰基础设施）。
	var (
		metricsMiddleware     gin.HandlerFunc
		metricsHandler        http.Handler
		codeObserver          authservice.CodeSendObserver
		refreshReplayObserver authservice.RefreshReplayObserver
		auditObserver         adminservice.AuditObserver
		compensatorObserver   revocation.Observer
	)
	var rateLimitObserver middleware.RateLimitFallbackObserver
	if cfg.MetricsEnabled {
		m := metrics.New()
		if sqlDB != nil {
			// 两种驱动的生产实现都是 bunstore 单池，impl 恒为 bun；label 保留以兼容既有看板（T2-5 决策）。
			prometheus.WrapRegistererWith(prometheus.Labels{"impl": "bun"}, m.Registerer()).
				MustRegister(metrics.NewSQLDBCollector(sqlDB))
		}
		m.Registerer().MustRegister(metrics.NewRedisCollector(rdb))
		metricsMiddleware = m.Middleware()
		metricsHandler = m.Handler()
		codeObserver = m
		refreshReplayObserver = m
		auditObserver = m
		rateLimitObserver = m
		compensatorObserver = m
	}

	// 补偿器在指标装配之后创建：积压量与重试结果需要可观测。
	compensatorOpts := []revocation.Option{revocation.WithLogger(logger)}
	if compensatorObserver != nil {
		compensatorOpts = append(compensatorOpts, revocation.WithObserver(compensatorObserver))
	}
	compensator := revocation.NewCompensator(storage.PendingRevocations(), revoker, compensatorOpts...)

	// 限流存储策略：严格模式下 Redis 限流脚本加载失败直接中止启动（生产默认开启）；
	// 允许降级模式（开发或显式 RATE_LIMIT_REDIS_STRICT=false）则打日志、上报指标并退回进程内内存限流。
	rateLimitOpts := []middleware.RateLimitOption{
		middleware.WithRateLimitLogger(logger),
		middleware.WithRateLimitStrictRedis(cfg.RateLimitRedisStrict),
	}
	if rateLimitObserver != nil {
		rateLimitOpts = append(rateLimitOpts, middleware.WithRateLimitFallbackObserver(rateLimitObserver))
	}

	codeSender, err := buildCodeSender(cfg, logger)
	if err != nil {
		storage.Close()
		_ = rdb.Close()
		return nil, err
	}
	codeChannels, err := resolveCodeChannels(cfg, codeSender, logger)
	if err != nil {
		storage.Close()
		_ = rdb.Close()
		return nil, err
	}

	passwordWriter := revocation.NewPasswordWriter(storage, storage.PendingRevocations(), revoker, logger)
	authSvc := authservice.New(storage.Users(), authservice.NewRedisCacheStore(rdb),
		authservice.WithTokenIssuer(tokenIssuer),
		authservice.WithOAuthRepo(storage.OAuth()),
		authservice.WithUserOAuthTxRunner(storage),
		authservice.WithPasswordUpdater(passwordWriter),
		authservice.WithLogger(logger),
		authservice.WithCodePrefix(cfg.RedisKeyPrefix),
		authservice.WithMockCodeFallback(cfg.AuthMockCodeEnabled),
		authservice.WithCodeSender(codeSender),
		authservice.WithCodeChannels(codeChannels),
		authservice.WithCodeQuota(cfg.AuthCodeDailyLimitPerTarget, cfg.AuthCodeDailyLimitPerIP),
		authservice.WithCodeMaxAttempts(cfg.AuthCodeMaxAttempts),
		authservice.WithCodeSendObserver(codeObserver),
		authservice.WithRefreshReplayObserver(refreshReplayObserver),
		authservice.WithOAuthDevMode(cfg.OAuthDevMode),
		authservice.WithOAuthProviders(cfg.OAuthProviders),
		authservice.WithOAuthVerifier(buildOAuthVerifier(cfg, logger, tel)),
		authservice.WithSessionStore(sessionStore),
		authservice.WithRedisFailOpen(cfg.AuthRedisFailOpen),
		authservice.WithRequireCodeForPasswordRegister(cfg.AuthRequireCodeForPasswordRegister),
	)
	userSvc := userservice.New(storage.Users(),
		userservice.WithLogger(logger),
		userservice.WithPasswordUpdater(passwordWriter),
	)
	adminSvc := adminservice.New(storage.Users(),
		adminservice.WithLogger(logger),
		adminservice.WithUserAuditTxRunner(storage),
		adminservice.WithAuditObserver(auditObserver),
		adminservice.WithSessionRevoker(revoker),
		adminservice.WithPendingRevocations(storage.PendingRevocations()),
	)
	todoSvc := todoservice.New(storage.Todos(), todoservice.WithLogger(logger))
	// scaffold:services

	authMiddleware := middleware.Auth(tokenIssuer, sessionStore, cfg.AuthRedisFailOpen, logger)
	publicRateLimit, userRateLimit, authRateLimit, err := buildRateLimitMiddlewares(cfg, rdb, rateLimitOpts...)
	if err != nil {
		storage.Close()
		_ = rdb.Close()
		return nil, err
	}

	deps := &internalhttp.Deps{
		Cfg:               cfg,
		Logger:            logger,
		MetricsMiddleware: metricsMiddleware,
		MetricsHandler:    metricsHandler,
		TracingMiddleware: tel.HTTPMiddleware(),
		ReadyChecks: []internalhttp.ReadyCheck{
			{Name: cfg.DBDriver, Check: databaseReadyCheck(storage)},
			{Name: "Redis", Check: redisReadyCheck(rdb)},
		},
		// 每新增一个业务模块，只需在此追加一项，router 与 Deps 无需改动。
		// 限流策略由各模块按路由分组显式声明：公开模块传 publicRateLimit，鉴权模块传 authMiddleware + userRateLimit。
		Modules: []internalhttp.Module{
			internalhttp.AuthModule{Svc: authSvc, PublicRateLimit: publicRateLimit, AuthRateLimit: authRateLimit},
			internalhttp.UserModule{Svc: userSvc, Auth: authMiddleware, RateLimit: userRateLimit},
			internalhttp.TodoModule{Svc: todoSvc, Auth: authMiddleware, RateLimit: userRateLimit},
			internalhttp.AdminModule{Svc: adminSvc, Auth: authMiddleware, RateLimit: userRateLimit, RoleLookup: adminSvc.Authorize},
			// scaffold:modules
		},
	}

	router, err := internalhttp.NewRouter(deps)
	if err != nil {
		storage.Close()
		_ = rdb.Close()
		return nil, err
	}

	server := &http.Server{
		Addr:              cfg.ServerAddr,
		Handler:           router,
		ReadHeaderTimeout: cfg.ServerReadHeaderTimeout,
		ReadTimeout:       cfg.ServerReadTimeout,
		WriteTimeout:      cfg.ServerWriteTimeout,
		IdleTimeout:       cfg.ServerIdleTimeout,
	}

	// 补偿循环在装配全部成功后才启动（失败路径不再需要收尾它）。
	reconcileCtx, cancelReconcile := context.WithCancel(context.Background())
	go compensator.Run(reconcileCtx)

	return &App{
		Cfg:             cfg,
		Logger:          logger,
		SQLDB:           sqlDB,
		Redis:           rdb,
		Store:           storage,
		Telemetry:       tel,
		HTTP:            deps,
		Router:          router,
		Server:          server,
		cancelReconcile: cancelReconcile,
		reconcileDone:   compensator.Done(),
	}, nil
}

func buildTokenIssuer(cfg *config.Config) (*auth.TokenIssuer, error) {
	if len(cfg.JWTKeys) > 0 {
		return auth.NewTokenIssuerWithKeys(cfg.JWTActiveKID, cfg.JWTKeys, cfg.JWTSecret, cfg.JWTAccessTokenTTL, cfg.JWTRefreshTokenTTL)
	}
	return auth.NewTokenIssuer(cfg.JWTSecret, cfg.JWTAccessTokenTTL, cfg.JWTRefreshTokenTTL), nil
}

// buildRateLimitMiddlewares 装配公开、用户、敏感认证三组限流中间件。
// 严格模式下任一 Redis 限流 store 初始化失败（如 Lua 脚本加载失败）都会向上返回错误，
// 由 app.New 清理已建连接并中止启动。
func buildRateLimitMiddlewares(
	cfg *config.Config,
	rdb redis.UniversalClient,
	opts ...middleware.RateLimitOption,
) (publicRL, userRL, authRL gin.HandlerFunc, err error) {
	publicRL, err = middleware.RateLimit(cfg.RateLimitPerMinute, rdb, cfg.RedisKeyPrefix, opts...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("init public rate limiter: %w", err)
	}
	userRL, err = middleware.RateLimitByUser(cfg.RateLimitUserPerMinute, rdb, cfg.RedisKeyPrefix, opts...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("init user rate limiter: %w", err)
	}
	// 登录/注册/重置密码单独限流：公共桶（60–120/min/IP）挡不住撞库与 bcrypt CPU 放大，
	// 因此在 AuthModule 的分组级 IP 限流之外再叠加更小的独立配额。
	authRL, err = middleware.AuthRateLimit(cfg.AuthRateLimitPerMinuteOrDefault(), rdb, cfg.RedisKeyPrefix, opts...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("init auth rate limiter: %w", err)
	}
	return publicRL, userRL, authRL, nil
}

// databaseReadyCheck 构造 /ready 使用的数据库探针。
func databaseReadyCheck(db repo.Storage) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if db == nil {
			return errors.New("database storage is nil")
		}
		return db.Ping(ctx)
	}
}

// redisReadyCheck 构造 /ready 使用的 Redis 探针。
func redisReadyCheck(rdb redis.UniversalClient) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if rdb == nil {
			return errors.New("redis client is nil")
		}
		return rdb.Ping(ctx).Err()
	}
}

// buildCodeSender 按配置装配验证码下发器。
//
// 接入更多服务商（如阿里云/腾讯云短信）：实现 sender.Provider，按渠道追加到 providers，
// NewRouter 会在同一渠道内按注册顺序做故障转移。
//
// 生产环境（APP_ENV=production）必须配置至少一个真实 Provider（SMTP 或短信），
// 否则返回 error 让调用方决定如何处理——避免在装配阶段调用 logger.Fatal
// 导致资源未清理（PG pool、Redis conn 等已创建但无法 Close）。
func buildCodeSender(cfg *config.Config, logger *zap.Logger) (*sender.Router, error) {
	var providers []sender.Provider

	// 邮件：配置了 SMTP 即启用真实邮件下发。超时按配置下发，
	// 与 app.send_code_request_timeout 的不变量链由 config.Validate 在启动时保证。
	if cfg.SMTPHost != "" {
		providers = append(providers, sender.NewSMTPProvider(
			cfg.SMTPHost, cfg.SMTPPort, cfg.SMTPUsername, cfg.SMTPPassword, cfg.SMTPFrom,
			sender.WithSMTPTimeouts(cfg.SMTPDialTimeout, cfg.SMTPSendTimeout),
		))
	}

	// 短信：示例脚手架未内置真实运营商，按上方注释接入后追加到 providers。

	if cfg.AuthMockCodeEnabled {
		// 开发模式显式启用 mock：追加 MockProvider，验证码固定 123456
		providers = append(providers, sender.NewMockProvider(logger))
	} else if len(providers) == 0 {
		// 未配置任何真实 Provider：开发环境回退 mock（仅日志），生产环境返回 error
		if cfg.IsProd() {
			return nil, errors.New("生产环境未配置真实验证码服务商（SMTP 或短信），请在 .env 中设置 SMTP_* 或接入短信运营商")
		}
		logger.Warn("未配置真实验证码服务商，回退到 mock（仅日志，生产环境请接入真实短信/邮件服务）")
		providers = append(providers, sender.NewMockProvider(logger))
	}

	return sender.NewRouter(logger, providers...), nil
}

// resolveCodeChannels 决定哪些渠道对业务可见。
//
// 语义：
//   - auth.code_channels 为空（默认）：自动按已有 Provider 推导。只接了 SMTP 时 sms 自动禁用，
//     避免「启动成功、运行期请求 sms 得到 500」；同时打 Warn 提醒运维。
//   - auth.code_channels 显式配置：每个渠道都必须有 Provider，否则启动失败（fail fast）。
//
// 这样默认行为不破坏「只配 SMTP」的既有部署，而需要严格约束的部署可以显式声明。
func resolveCodeChannels(cfg *config.Config, router *sender.Router, logger *zap.Logger) ([]string, error) {
	supported := make(map[string]struct{}, len(sender.AllChannels))
	for _, ch := range router.Channels() {
		supported[string(ch)] = struct{}{}
	}

	if len(cfg.AuthCodeChannels) > 0 {
		out := make([]string, 0, len(cfg.AuthCodeChannels))
		seen := make(map[string]struct{}, len(cfg.AuthCodeChannels))
		for _, raw := range cfg.AuthCodeChannels {
			ch := strings.ToLower(strings.TrimSpace(raw))
			if _, dup := seen[ch]; dup {
				continue
			}
			if _, ok := supported[ch]; !ok {
				return nil, fmt.Errorf("auth.code_channels 配置了渠道 %q，但没有可用的 Provider（当前可用：%s）",
					ch, strings.Join(channelNames(router.Channels()), ", "))
			}
			seen[ch] = struct{}{}
			out = append(out, ch)
		}
		return out, nil
	}

	out := channelNames(router.Channels())
	if len(out) == 0 {
		return nil, errors.New("没有任何可用的验证码下发渠道")
	}
	if !containsString(out, string(sender.ChannelSMS)) {
		logger.Warn("短信渠道未配置服务商，已自动禁用 sms；如需启用请接入短信 Provider 或在 auth.code_channels 中显式声明")
	}
	return out, nil
}

func channelNames(channels []sender.Channel) []string {
	out := make([]string, 0, len(channels))
	for _, ch := range channels {
		out = append(out, string(ch))
	}
	return out
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

// buildOAuthVerifier 按配置装配第三方登录 token 校验器。
//
// 接入更多平台：实现 oauth.Provider 并追加到 providers。
// dev_mode=true 时 Router 允许客户端仅传 open_id 跳过远程校验（本地联调）。
// 各平台 HTTP Client 均挂载 telemetry.OAuthHTTPTransport（关闭追踪时透传默认 Transport）。
func buildOAuthVerifier(cfg *config.Config, logger *zap.Logger, tel *telemetry.Telemetry) oauth.Verifier {
	var providers []oauth.Provider

	providers = append(providers,
		oauth.NewWechatProvider(
			oauth.WechatConfig{AppID: cfg.OAuthWechatAppID},
			oauth.WithHTTPTransport(tel.OAuthHTTPTransport(oauth.ProviderWechat, nil)),
		),
		oauth.NewAppleProvider(
			oauth.AppleConfig{ClientID: cfg.OAuthAppleClientID},
			oauth.WithHTTPTransport(tel.OAuthHTTPTransport(oauth.ProviderApple, nil)),
		),
		oauth.NewGoogleProvider(
			oauth.GoogleConfig{ClientID: cfg.OAuthGoogleClientID},
			oauth.WithHTTPTransport(tel.OAuthHTTPTransport(oauth.ProviderGoogle, nil)),
		),
	)

	return oauth.NewRouter(logger, cfg.OAuthDevMode, providers...)
}

// Shutdown 先等待在途请求完成。ctx 只限制 HTTP 排空，超时后主动断开剩余连接，
// 再按独立预算清理后台任务与资源。调用方必须区分正常退出和强制收尾。
func (a *App) Shutdown(ctx context.Context) error {
	var drainErr error
	if a.Server != nil {
		if err := a.Server.Shutdown(ctx); err != nil {
			if a.Logger != nil {
				a.Logger.Warn("HTTP server shutdown failed; forcing connections closed", zap.Error(err))
			}
			drainErr = errors.Join(fmt.Errorf("drain HTTP: %w", err), a.Server.Close())
		}
	}
	return errors.Join(drainErr, a.closeResources())
}

// Close 关闭基础资源（PG、Redis）。
// 数据库句柄由 Storage 持有并关闭（PG/MySQL 的 Store 都拥有句柄）；
// nil 判断只兜底零值 App，不承担异常装配下的句柄清理。
func (a *App) Close() {
	_ = a.closeResources()
}

func (a *App) closeResources() error {
	var closeErr error
	// 先停后台补偿循环：它持有 DB/Redis 句柄，必须在关闭连接前退出。
	if a.cancelReconcile != nil {
		a.cancelReconcile()
		a.cancelReconcile = nil
	}
	// 取消信号只保证「下一轮不再开始」，在途的 ReconcileOnce 仍在用 DB/Redis；
	// 必须等它真正返回再关资源，否则停机瞬间会打出 "database/redis is closed"。
	// 超时兜底：补偿器卡在不可中断的驱动调用里时，宁可带着告警继续关，也不让停机挂死。
	if a.reconcileDone != nil {
		select {
		case <-a.reconcileDone:
		case <-time.After(compensatorShutdownWait):
			closeErr = errors.New("session revocation compensator did not stop in time")
			if a.Logger != nil {
				a.Logger.Warn("session revocation compensator did not stop in time, closing DB/Redis anyway")
			}
		}
		a.reconcileDone = nil
	}
	// 先刷出在途 span：追踪导出依赖 batch goroutine，必须在进程退出前收尾（幂等）。
	if a.Telemetry != nil {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := a.Telemetry.Shutdown(flushCtx); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("flush telemetry: %w", err))
			if a.Logger != nil {
				a.Logger.Warn("telemetry shutdown failed", zap.Error(err))
			}
		}
		cancel()
	}
	if a.Store != nil {
		a.Store.Close()
	}
	if a.Redis != nil {
		if err := a.Redis.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("close Redis: %w", err))
		}
	}
	return closeErr
}
