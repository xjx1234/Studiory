package http

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"time"

	"backend/internal/http/middleware"

	ginzap "github.com/gin-contrib/zap"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// sendCodeRoute 是 AuthModule 注册的发码端点路由模板，也是唯一需要放宽请求预算的路由。
// 这里写的是完整模板路径，必须与 module.go 的分组注册保持一致：
// TestSendCodeRouteMatchesRegistration 会把真实注册的路径逐一比对，防止改路由名后预算静默失效。
const sendCodeRoute = "/api/v1/auth/send-code"

// NewRouter 构建 Gin 路由：先挂全局中间件，再逐个注册 deps.Modules。
//
// 中间件顺序：RequestID → Tracing(可选) → Metrics(可选) → … → Safe → Timeout → CORS
// CORS 必须在限流之前：429/503 也是浏览器要读的响应，缺了 Access-Control-Allow-Origin
// 前端只会看到 CORS 报错，看不到「请求过于频繁」或「服务不可用」。
// 预检 OPTIONS 由 CORS 直接 204 结束，不会被计入任何路由级限流。
// 限流不再全局挂载：/health、/ready、/metrics 不限流；公开模块/路由自行挂载 PublicRateLimit(IP)，
// 已鉴权模块自行挂载 Auth + UserRateLimit(user_id)，详见 module.go。
func NewRouter(deps *Deps) (*gin.Engine, error) {
	if err := validateDeps(deps); err != nil {
		return nil, err
	}

	logger := deps.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	r := gin.New()
	// Gin 出厂默认信任所有代理（0.0.0.0/0），客户端只要带上 X-Forwarded-For 就能自定义
	// 限流分桶键，IP 限流形同虚设。这里改成按配置收紧：trusted_proxies 为空时不信任任何
	// 代理，XFF 被完全忽略，只认 TCP 对端地址；部署在 nginx/SLB 之后才填入代理网段。
	if err := r.SetTrustedProxies(deps.Cfg.ServerTrustedProxies); err != nil {
		return nil, fmt.Errorf("invalid server.trusted_proxies: %w", err)
	}
	if deps.Cfg.IsProd() && len(deps.Cfg.ServerTrustedProxies) == 0 {
		logger.Warn("server.trusted_proxies 为空：忽略 X-Forwarded-For，限流按 TCP 对端地址计数；" +
			"若部署在反向代理/LB 之后，所有用户会共享同一个 IP 限流桶，请配置代理网段")
	}

	r.Use(middleware.RequestID())
	r.Use(injectRequestLogger(logger))
	// 追踪紧跟 RequestID：span 必须早于访问日志与业务中间件建立，
	// AccessLogFields 与 service 日志才能从 ctx 读到 trace_id/span_id。
	if deps.TracingMiddleware != nil {
		r.Use(deps.TracingMiddleware)
	}
	if deps.MetricsMiddleware != nil {
		r.Use(deps.MetricsMiddleware)
	}
	r.Use(middleware.SecurityHeaders(deps.Cfg.IsProd()))
	r.Use(middleware.I18n())
	r.Use(ginzap.GinzapWithConfig(logger, &ginzap.Config{
		TimeFormat:   time.RFC3339,
		UTC:          true,
		DefaultLevel: zapcore.InfoLevel,
		Context:      middleware.AccessLogFields,
	}))
	r.Use(ginzap.RecoveryWithZap(logger, true))
	r.Use(middleware.Safe())
	// 请求级超时：ctx 透传给 CORS/限流/Auth 以及 handler 内的 DB/Redis 调用。
	// 放在访问日志与 Recovery 之内、业务中间件之外——这样 503 仍会被 ginzap 记录为最终状态码，
	// 同时 CORS 头也能加到超时响应上。
	// send-code 单独放宽预算：它同步外呼 SMTP/短信，全局 5s 装不下内层超时之和。
	r.Use(middleware.Timeout(deps.Cfg.ServerRequestTimeout,
		middleware.RouteBudget{Path: sendCodeRoute, Budget: deps.Cfg.SendCodeRequestBudget()}))
	// CORS 先于模块路由级限流：让 429/503 也带上跨域头；预检在这里直接结束，不占用限流配额。
	r.Use(middleware.CORS(middleware.CORSOptions{
		AllowOrigins:     deps.Cfg.CORSAllowOrigins,
		AllowCredentials: deps.Cfg.CORSAllowCredentials,
	}))

	registerHealthRoutes(r, deps)

	if deps.MetricsHandler != nil {
		handler := gin.WrapH(deps.MetricsHandler)
		if deps.Cfg.MetricsToken != "" {
			handler = metricsBearerAuth(deps.Cfg.MetricsToken, handler)
		}
		r.GET("/metrics", handler)
	}

	v1 := r.Group("/api/v1")
	for _, module := range deps.Modules {
		if err := module.Register(v1); err != nil {
			return nil, fmt.Errorf("%s module: %w", module.Name(), err)
		}
	}

	return r, nil
}

// validateDeps 只校验路由器自身依赖；各模块的 service / 中间件由 Module.Register 自行校验，
// 缺依赖时同样在启动阶段返回错误。
func validateDeps(deps *Deps) error {
	if deps == nil {
		return errors.New("http deps is nil")
	}
	if deps.Cfg == nil {
		return errors.New("cfg is required")
	}
	if len(deps.ReadyChecks) == 0 {
		return errors.New("ReadyChecks is required")
	}
	if len(deps.Modules) == 0 {
		return errors.New("modules is required")
	}
	return nil
}

// metricsBearerAuth 校验 /metrics 请求的 Bearer token。
// 对应 Prometheus scrape_config 的 bearer_token 字段（发送 Authorization: Bearer <token>）。
// 不支持 query 参数传递：URL 中的 token 会随访问日志落盘，违背密钥不落日志原则。
func metricsBearerAuth(token string, next gin.HandlerFunc) gin.HandlerFunc {
	expected := []byte("Bearer " + token)
	return func(c *gin.Context) {
		auth := []byte(c.GetHeader("Authorization"))
		// 常数时间比较，避免通过响应时延逐字符猜解 token
		if subtle.ConstantTimeCompare(auth, expected) != 1 {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		next(c)
	}
}
