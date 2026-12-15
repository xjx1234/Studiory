// Package telemetry 装配 OTel traces-only 的 provider 与埋点适配器。
//
// 只有装配层（internal/app）引用本包；业务与传输层不依赖 OTel SDK，
// 日志关联通过 context 中的 span 完成。边界与安全约束见 ADR 0005。
package telemetry

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.39.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

const (
	serviceNamespace  = "studiory"
	defaultTracesPath = "/v1/traces"
)

// Options 是追踪装配参数，字段与 config.Tracing* 一一对应。
type Options struct {
	Enabled        bool
	ServiceName    string
	ServiceVersion string
	Environment    string
	// Endpoint 支持 host:port（TLS 由 Insecure 决定）或完整 URL（scheme 决定 TLS）。
	// URL 省略路径时补 /v1/traces，显式路径原样保留；非法值由 Setup 返回 error。
	Endpoint    string
	Insecure    bool
	SampleRatio float64
	Logger      *zap.Logger
}

// Telemetry 持有 provider；零值（关闭态）的所有适配器均为 no-op。
type Telemetry struct {
	provider    *sdktrace.TracerProvider
	propagator  propagation.TextMapPropagator
	serviceName string

	shutdownOnce sync.Once
	shutdownErr  error
}

// Setup 构造并安装全局 TracerProvider/Propagator/ErrorHandler。
// 必须早于 DB、Redis 与路由的构造（otelgin 等默认读取全局状态）。
func Setup(ctx context.Context, opts Options) (*Telemetry, error) {
	return setup(ctx, opts, nil)
}

// setup 的 exporter 参数仅供测试注入内存导出器。
func setup(ctx context.Context, opts Options, exporter sdktrace.SpanExporter) (*Telemetry, error) {
	if !opts.Enabled {
		return &Telemetry{}, nil
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	endpoint, err := endpointURL(opts.Endpoint, opts.Insecure)
	if err != nil {
		return nil, err
	}
	if exporter == nil {
		exporter, err = newExporter(ctx, endpoint)
		if err != nil {
			return nil, err
		}
	}
	if endpoint.Scheme == "http" && opts.Environment == "production" {
		opts.Logger.Warn("OTLP trace 导出使用明文 HTTP，生产环境建议 TLS 或内网 collector",
			zap.String("endpoint", opts.Endpoint))
	}

	res := resource.NewSchemaless(
		semconv.ServiceName(opts.ServiceName),
		semconv.ServiceNamespace(serviceNamespace),
		semconv.ServiceVersion(opts.ServiceVersion),
		semconv.DeploymentEnvironmentName(opts.Environment),
	)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(opts.SampleRatio))),
	)
	prop := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{})

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(prop)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		opts.Logger.Warn("OTel 运行时错误（导出批次可能被丢弃）", zap.Error(err))
	}))

	return &Telemetry{provider: tp, propagator: prop, serviceName: opts.ServiceName}, nil
}

func newExporter(ctx context.Context, endpoint *url.URL) (sdktrace.SpanExporter, error) {
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint.String()))
	if err != nil {
		return nil, fmt.Errorf("创建 OTLP/HTTP trace 导出器: %w", err)
	}
	return exporter, nil
}

// endpointURL 校验并归一化 tracing.endpoint，统一返回完整 URL：
//   - host:port：scheme 由 insecure 决定，路径补 /v1/traces；
//   - http(s) URL：scheme 决定 TLS；禁止 userinfo/query/fragment；
//     省略路径时补 /v1/traces（pinned otlptracehttp v1.47 对空路径按 "/" 发送，
//     与文档示例 https://collector:4318 的预期不符），显式路径原样保留。
//
// 不依赖 otlptracehttp.WithEndpointURL 兜底解析：它对非法 URL 只记全局错误并保留
// 默认 endpoint，会让配置错误静默漂移到 localhost:4318。
func endpointURL(raw string, insecure bool) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("tracing.endpoint 不能为空")
	}
	if !strings.Contains(raw, "://") {
		host, port, err := net.SplitHostPort(raw)
		if err != nil {
			return nil, fmt.Errorf("tracing.endpoint %q 必须是 host:port 或完整 http(s) URL: %w", raw, err)
		}
		if host == "" {
			return nil, fmt.Errorf("tracing.endpoint %q 缺少主机名", raw)
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("tracing.endpoint %q 的端口必须在 1-65535", raw)
		}
		scheme := "https"
		if insecure {
			scheme = "http"
		}
		hostPort := net.JoinHostPort(host, port)
		// 直接构造 URL 而不拼接字符串再 url.Parse：URL.Host 中 IPv6 zone 的 "%" 是
		// 未编码形式，url.Parse 会把 "://[fe80::1%25en0]:4318" 解码成 "[fe80::1%en0]:4318"
		// 与拼接值不等而误拒，裸 "%en0" 则直接 invalid URL escape；URL.String() 负责编码为 %25。
		u := &url.URL{Scheme: scheme, Host: hostPort, Path: defaultTracesPath}
		// 回解析校验 host 合法性：含空白、"/"、"@"、"?"、"#" 等字符的 host 会被
		// URL.String() 转义成 URL 不允许的 percent-escape，url.Parse 拒绝。
		if reparsed, err := url.Parse(u.String()); err != nil ||
			reparsed.Host != u.Host || reparsed.Path != defaultTracesPath {
			return nil, fmt.Errorf("tracing.endpoint %q 主机格式无效", raw)
		}
		return u, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("tracing.endpoint %q 不是合法 URL: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("tracing.endpoint %q 的 scheme 只能是 http 或 https", raw)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("tracing.endpoint %q 缺少主机名", raw)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("tracing.endpoint %q 的端口必须在 1-65535", raw)
		}
	}
	if u.User != nil {
		return nil, fmt.Errorf("tracing.endpoint %q 不允许携带用户信息（认证请用 OTEL_EXPORTER_OTLP_HEADERS）", raw)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("tracing.endpoint %q 不允许携带查询串或片段", raw)
	}
	if u.Path == "" {
		u.Path = defaultTracesPath
	}
	return u, nil
}

// Enabled 报告追踪是否处于启用态；nil 接收者安全。
func (t *Telemetry) Enabled() bool {
	return t != nil && t.provider != nil
}

// HTTPMiddleware 返回 HTTP server span 中间件；关闭时返回 nil。
func (t *Telemetry) HTTPMiddleware() gin.HandlerFunc {
	if !t.Enabled() {
		return nil
	}
	return otelgin.Middleware(t.serviceName,
		otelgin.WithTracerProvider(t.provider),
		otelgin.WithPropagators(t.propagator),
	)
}

// TracerProvider 返回已安装的 provider；关闭时返回 nil。
// bun 埋点由 internal/repo/factory 基于该 provider 构造（bun 引用只允许在 repo 层）。
func (t *Telemetry) TracerProvider() trace.TracerProvider {
	if !t.Enabled() {
		return nil
	}
	return t.provider
}

// InstrumentRedis 给已创建的 Redis 客户端挂 tracing hook；关闭时 no-op。
func (t *Telemetry) InstrumentRedis(rdb redis.UniversalClient) error {
	if !t.Enabled() || rdb == nil {
		return nil
	}
	// Redis 存验证码、短信正文与令牌：必须关闭原始命令记录，避免敏感值进入 span。
	if err := redisotel.InstrumentTracing(rdb,
		redisotel.WithTracerProvider(t.provider),
		redisotel.WithDBStatement(false),
	); err != nil {
		return fmt.Errorf("安装 Redis tracing hook: %w", err)
	}
	return nil
}

// Shutdown 同步刷出在途 span；可重复调用，结果缓存。
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if !t.Enabled() {
		return nil
	}
	t.shutdownOnce.Do(func() {
		t.shutdownErr = t.provider.Shutdown(ctx)
	})
	return t.shutdownErr
}
