package middleware

import (
	"errors"
	"time"

	"backend/pkg/errcode"
	"backend/pkg/resp"

	"github.com/gin-gonic/gin"
	"github.com/ulule/limiter/v3"
	ginmiddleware "github.com/ulule/limiter/v3/drivers/middleware/gin"
	memory "github.com/ulule/limiter/v3/drivers/store/memory"
	limiteredis "github.com/ulule/limiter/v3/drivers/store/redis"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// RateLimitFallbackObserver 接收限流存储降级事件（由 metrics 实现，可为 nil）。
type RateLimitFallbackObserver interface {
	ObserveRateLimitFallback(scope string)
}

type rateLimitOptions struct {
	logger   *zap.Logger
	observer RateLimitFallbackObserver
	strict   bool
}

// RateLimitOption 配置限流中间件的行为与可观测性。
type RateLimitOption func(*rateLimitOptions)

// WithRateLimitLogger 注入日志器：Redis 存储不可用时用它记录 Error。
func WithRateLimitLogger(l *zap.Logger) RateLimitOption {
	return func(o *rateLimitOptions) {
		if l != nil {
			o.logger = l
		}
	}
}

// WithRateLimitFallbackObserver 注入降级指标观察者。
func WithRateLimitFallbackObserver(observer RateLimitFallbackObserver) RateLimitOption {
	return func(o *rateLimitOptions) {
		if observer != nil {
			o.observer = observer
		}
	}
}

// WithRateLimitStrictRedis 配置限流 store 的严格启动模式：
// 当 strict=true 且 Redis store 初始化（如 Lua 脚本加载）失败或未提供 rdb 时，
// 构造器返回错误而非降级为进程内内存限流。
func WithRateLimitStrictRedis(strict bool) RateLimitOption {
	return func(o *rateLimitOptions) {
		o.strict = strict
	}
}

// RateLimit 对公开/未登录路由按客户端 IP 限流，应挂在公开路由分组或模块上（不再全局挂载）。
//
// /health、/ready、/metrics 应在 root 引擎上直接注册且不挂载任何限流中间件，
// 避免 LB 高频探活触发 429 或被限流层自身（依赖 Redis）短路；
// 已鉴权模块（如 /user、/admin、/orders）应单独挂载 Auth + RateLimitByUser，
// 不叠加本中间件，避免同 NAT 下多用户共享 IP 配额。
// rdb 非空时使用 Redis 分布式 store，否则按严格模式报错或回退进程内 memory store。
func RateLimit(perMinute int, rdb redis.UniversalClient, redisKeyPrefix string, opts ...RateLimitOption) (gin.HandlerFunc, error) {
	return newRateLimiter(perMinute, rdb, redisKeyPrefix, "ip", func(c *gin.Context) string {
		return c.ClientIP()
	}, opts...)
}

// RateLimitByUser 对已鉴权路由按 user_id 限流，应挂在 Auth 中间件之后。
func RateLimitByUser(perMinute int, rdb redis.UniversalClient, redisKeyPrefix string, opts ...RateLimitOption) (gin.HandlerFunc, error) {
	return newRateLimiter(perMinute, rdb, redisKeyPrefix, "uid", func(c *gin.Context) string {
		raw, exists := c.Get(ContextKeyUserID)
		if !exists {
			return ""
		}
		id, ok := raw.(string)
		if !ok || id == "" {
			return ""
		}
		return id
	}, opts...)
}

// AuthRateLimit 对登录/注册/重置密码按客户端 IP 限流，配额独立于公开路由的公共桶（scope=auth）。
//
// 为什么要单独一层：这些端点涉及高开销凭证校验（如 bcrypt）或敏感账号操作，
// 而公开桶按 60–120/min/IP 放行，挡不住撞库与资源放大。
// 在 AuthModule 中会在分组级 PublicRateLimit 之后再叠加本中间件：
// 同一客户端既受公开 IP 总桶约束，也在登录/注册/重置密码上受更严的专用桶限制。
// 客户端 IP 取值沿用全局配置的 trusted_proxies：未配置时只认 TCP 对端，XFF 一律忽略。
func AuthRateLimit(perMinute int, rdb redis.UniversalClient, redisKeyPrefix string, opts ...RateLimitOption) (gin.HandlerFunc, error) {
	return newRateLimiter(perMinute, rdb, redisKeyPrefix, "auth", func(c *gin.Context) string {
		return c.ClientIP()
	}, opts...)
}

func newRateLimiter(
	perMinute int,
	rdb redis.UniversalClient,
	redisKeyPrefix, scope string,
	keyGetter ginmiddleware.KeyGetter,
	opts ...RateLimitOption,
) (gin.HandlerFunc, error) {
	if perMinute <= 0 {
		perMinute = 120
	}
	rate := limiter.Rate{
		Period: 1 * time.Minute,
		Limit:  int64(perMinute),
	}

	var cfg rateLimitOptions
	for _, opt := range opts {
		opt(&cfg)
	}

	store, err := newLimiterStore(rdb, redisKeyPrefix, scope, cfg)
	if err != nil {
		return nil, err
	}
	instance := limiter.New(store, rate)

	return ginmiddleware.NewMiddleware(instance,
		ginmiddleware.WithKeyGetter(keyGetter),
		ginmiddleware.WithExcludedKey(func(key string) bool { return key == "" }),
		ginmiddleware.WithLimitReachedHandler(func(c *gin.Context) {
			resp.Fail(c, errcode.ErrTooManyRequests)
		}),
		// limiter 库默认的 OnError 会 panic，被 Recovery 兜成「500 + 空 body」——
		// Redis 抖动时全站接口都会变成无法解析的错误响应。这里换成统一 JSON 信封，
		// 并把原始错误挂到 c.Errors 供访问日志与排障使用。
		ginmiddleware.WithErrorHandler(func(c *gin.Context, err error) {
			_ = c.Error(err) //nolint:errcheck // gin 内部记录用，不影响响应
			resp.Fail(c, errcode.ErrServiceUnavailable)
		}),
	), nil
}

// newLimiterStore 创建限流存储。
//
// 严格模式（opts.strict=true）下：未传 rdb 或 Redis store 初始化失败（如 Lua 脚本加载失败）
// 会直接返回错误，阻止多副本退化为各自计数；
// 非严格模式（默认开发/显式兼容）下：记录 Error 日志并上报降级指标，退回进程内 memory store。
func newLimiterStore(rdb redis.UniversalClient, redisKeyPrefix, scope string, opts rateLimitOptions) (limiter.Store, error) {
	prefix := redisKeyPrefix
	if prefix == "" {
		prefix = "app"
	}

	if rdb == nil {
		if opts.strict {
			return nil, errors.New("rate limit (" + scope + "): redis client is nil in strict mode")
		}
		return memory.NewStore(), nil
	}

	s, err := limiteredis.NewStoreWithOptions(rdb, limiter.StoreOptions{
		Prefix:   prefix + ":limiter:" + scope,
		MaxRetry: 3,
	})
	if err == nil && s != nil {
		return s, nil
	}
	if err == nil {
		err = errors.New("limiter redis store returned nil")
	}

	logger := opts.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	if opts.strict {
		logger.Error("限流存储初始化失败（严格模式已启用，中止启动）",
			zap.String("scope", scope),
			zap.Error(err),
		)
		return nil, errors.New("rate limit (" + scope + ") redis store init failed: " + err.Error())
	}

	logger.Error("限流存储初始化失败，降级为进程内内存限流；多副本部署下实际阈值会放大为 per_minute × 副本数",
		zap.String("scope", scope),
		zap.Error(err),
	)
	if opts.observer != nil {
		opts.observer.ObserveRateLimitFallback(scope)
	}
	return memory.NewStore(), nil
}
