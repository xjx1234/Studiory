// Package telemetry 装配 OTel traces-only 的 provider 与埋点适配器。
//
// 只有装配层（internal/app）引用本包；业务与传输层不依赖 OTel SDK，
// 日志关联通过 context 中的 span 完成。边界与安全约束见 ADR 0005。
package telemetry

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/extra/bunotel"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.39.0"
	"go.uber.org/zap"
)

const serviceNamespace = "studiory"

// Options 是追踪装配参数，字段与 config.Tracing* 一一对应。
type Options struct {
	Enabled        bool
	ServiceName    string
	ServiceVersion string
	Environment    string
	// Endpoint 支持 host:port（TLS 由 Insecure 决定）或完整 URL（scheme 决定 TLS）。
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
	if exporter == nil {
		var err error
		exporter, err = newExporter(ctx, opts)
		if err != nil {
			return nil, err
		}
	}
	if opts.Insecure && opts.Environment == "production" && !strings.Contains(opts.Endpoint, "://") {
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

func newExporter(ctx context.Context, opts Options) (sdktrace.SpanExporter, error) {
	var expOpts []otlptracehttp.Option
	if strings.Contains(opts.Endpoint, "://") {
		expOpts = append(expOpts, otlptracehttp.WithEndpointURL(opts.Endpoint))
	} else {
		expOpts = append(expOpts, otlptracehttp.WithEndpoint(opts.Endpoint))
		if opts.Insecure {
			expOpts = append(expOpts, otlptracehttp.WithInsecure())
		}
	}
	exporter, err := otlptracehttp.New(ctx, expOpts...)
	if err != nil {
		return nil, fmt.Errorf("创建 OTLP/HTTP trace 导出器: %w", err)
	}
	return exporter, nil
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

// DBQueryHook 返回 bun 的 QueryHook，PG 与 MySQL 共用这一埋点；关闭时返回 nil。
func (t *Telemetry) DBQueryHook() bun.QueryHook {
	if !t.Enabled() {
		return nil
	}
	// 默认 WithFormattedQueries(false)：只记录占位符 SQL，不记录实参。
	return bunotel.NewQueryHook(bunotel.WithTracerProvider(t.provider))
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
