package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// keepSpansExporter 保留 InMemoryExporter 的 span：后者在 Shutdown 时会清空存储，
// 而本测试要验证 provider Shutdown 确实完成了 flush。
type keepSpansExporter struct {
	mem *tracetest.InMemoryExporter

	mu       sync.Mutex
	exported int
}

func (e *keepSpansExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	e.exported += len(spans)
	e.mu.Unlock()
	return e.mem.ExportSpans(ctx, spans)
}

func (e *keepSpansExporter) Shutdown(context.Context) error { return nil }

// preserveGlobals 在测试结束后恢复全局 OTel 状态，避免影响其他包。
func preserveGlobals(t *testing.T) {
	t.Helper()
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevHandler := otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		otel.SetErrorHandler(prevHandler)
	})
}

func newTestTelemetry(t *testing.T) (*Telemetry, *keepSpansExporter) {
	t.Helper()
	preserveGlobals(t)
	exp := &keepSpansExporter{mem: tracetest.NewInMemoryExporter()}
	tel, err := setup(context.Background(), Options{
		Enabled:        true,
		ServiceName:    "test-svc",
		ServiceVersion: "test",
		Environment:    "test",
		Endpoint:       "collector:4318",
		Insecure:       true,
		SampleRatio:    1,
		Logger:         zap.NewNop(),
	}, exp)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	return tel, exp
}

func TestDisabledIsNoop(t *testing.T) {
	tel, err := Setup(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Setup(disabled): %v", err)
	}
	if tel.Enabled() {
		t.Fatal("disabled telemetry reported enabled")
	}
	if tel.HTTPMiddleware() != nil {
		t.Error("HTTPMiddleware() != nil when disabled")
	}
	if tel.TracerProvider() != nil {
		t.Error("TracerProvider() != nil when disabled")
	}
	if err := tel.InstrumentRedis(nil); err != nil {
		t.Errorf("InstrumentRedis(nil) = %v, want nil", err)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown() = %v, want nil", err)
	}

	var nilTel *Telemetry
	if nilTel.Enabled() {
		t.Error("nil Telemetry reported enabled")
	}
	if err := nilTel.Shutdown(context.Background()); err != nil {
		t.Errorf("nil Telemetry Shutdown() = %v, want nil", err)
	}
}

func TestHTTPMiddlewareCreatesServerSpan(t *testing.T) {
	tel, exp := newTestTelemetry(t)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(tel.HTTPMiddleware())
	router.GET("/ping", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	const (
		traceID   = "4bf92f3577b34da6a3ce929d0e0e4736"
		parentID  = "00f067aa0ba902b7"
		tracepstr = "00-" + traceID + "-" + parentID + "-01"
	)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("traceparent", tracepstr)
	router.ServeHTTP(httptest.NewRecorder(), req)

	if err := tel.provider.ForceFlush(context.Background()); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}
	spans := exp.mem.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("span count = %d, want 1", len(spans))
	}
	span := spans[0]
	if span.Name != "GET /ping" {
		t.Errorf("span name = %q, want %q", span.Name, "GET /ping")
	}
	if span.SpanKind != trace.SpanKindServer {
		t.Errorf("span kind = %v, want server", span.SpanKind)
	}
	if got := span.SpanContext.TraceID().String(); got != traceID {
		t.Errorf("trace id = %s, want upstream %s", got, traceID)
	}
	if !span.Parent.IsRemote() || span.Parent.SpanID().String() != parentID {
		t.Errorf("parent = %v, want remote span %s", span.Parent, parentID)
	}
}

func TestShutdownFlushesAndIsIdempotent(t *testing.T) {
	tel, exp := newTestTelemetry(t)

	_, span := tel.provider.Tracer("test").Start(context.Background(), "manual")
	span.End()

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if got := len(exp.mem.GetSpans()); got != 1 {
		t.Errorf("exported spans after Shutdown = %d, want 1", got)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown = %v, want nil", err)
	}
}

func TestEndpointURL(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		insecure bool
		want     string
		wantErr  bool
	}{
		{"host port insecure", "collector:4318", true, "http://collector:4318/v1/traces", false},
		{"host port tls", "collector:4318", false, "https://collector:4318/v1/traces", false},
		{"ipv6 host port", "[::1]:4318", true, "http://[::1]:4318/v1/traces", false},
		{"ipv6 host port with zone", "[fe80::1%en0]:4318", true, "http://[fe80::1%25en0]:4318/v1/traces", false},
		{"ipv6 host port with zone tls", "[fe80::1%en0]:4318", false, "https://[fe80::1%25en0]:4318/v1/traces", false},
		{"url ipv6 with zone", "https://[fe80::1%25en0]:4318", true, "https://[fe80::1%25en0]:4318/v1/traces", false},
		{"url without path gets default", "https://collector:4318", true, "https://collector:4318/v1/traces", false},
		{"url explicit path preserved", "http://collector:4318/custom/traces", false, "http://collector:4318/custom/traces", false},
		{"url root path preserved", "http://collector:4318/", false, "http://collector:4318/", false},
		{"empty", "", true, "", true},
		{"whitespace", "   ", true, "", true},
		{"missing port", "collector", true, "", true},
		{"non-numeric port", "collector:abc", true, "", true},
		{"port zero", "collector:0", true, "", true},
		{"port too large", "collector:70000", true, "", true},
		{"empty host", ":4318", true, "", true},
		{"host containing slash", "foo/bar:4318", true, "", true},
		{"host containing at", "u@host:4318", true, "", true},
		{"scheme only", "http://", true, "", true},
		{"url missing host", "http://:4318", true, "", true},
		{"unsupported scheme", "ftp://collector:4318", true, "", true},
		{"url non-numeric port", "http://collector:abc", true, "", true},
		{"url port zero", "http://collector:0", true, "", true},
		{"url port too large", "http://collector:70000", true, "", true},
		{"url userinfo", "http://user:pw@collector:4318", true, "", true},
		{"url query", "http://collector:4318?token=x", true, "", true},
		{"url fragment", "http://collector:4318/#frag", true, "", true},
	}

	for _, tc := range cases {
		u, err := endpointURL(tc.raw, tc.insecure)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: endpointURL(%q) = %q, want error", tc.name, tc.raw, u.String())
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: endpointURL(%q) error = %v", tc.name, tc.raw, err)
			continue
		}
		if got := u.String(); got != tc.want {
			t.Errorf("%s: endpointURL(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}
}

func TestSetupRejectsInvalidEndpoint(t *testing.T) {
	preserveGlobals(t)
	for _, endpoint := range []string{"", "collector", "ftp://collector:4318", "http://user:pw@collector:4318", "http://collector:4318?x=1"} {
		tel, err := Setup(context.Background(), Options{
			Enabled:     true,
			ServiceName: "test-svc",
			Endpoint:    endpoint,
			Insecure:    true,
			SampleRatio: 1,
			Logger:      zap.NewNop(),
		})
		if err == nil {
			t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
			t.Errorf("Setup(endpoint=%q) succeeded, want error", endpoint)
		}
	}
}

// TestSetupURLWithoutPathPostsToDefaultTracesPath 锁定真实导出器行为：
// otlptracehttp v1.47 对空路径按 "/" 发送，配置 URL 省略路径时必须补 /v1/traces。
func TestSetupURLWithoutPathPostsToDefaultTracesPath(t *testing.T) {
	preserveGlobals(t)
	paths := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case paths <- r.URL.Path:
		default:
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tel, err := Setup(context.Background(), Options{
		Enabled:        true,
		ServiceName:    "test-svc",
		ServiceVersion: "test",
		Environment:    "test",
		Endpoint:       srv.URL, // httptest URL 不带路径
		Insecure:       true,
		SampleRatio:    1,
		Logger:         zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(tel.HTTPMiddleware())
	router.GET("/ping", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping", nil))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	select {
	case got := <-paths:
		if got != defaultTracesPath {
			t.Errorf("export path = %q, want %q", got, defaultTracesPath)
		}
	case <-time.After(time.Second):
		t.Fatal("no OTLP export request received after Shutdown")
	}
}

func TestSetupWarnsOnPlaintextInProduction(t *testing.T) {
	cases := []struct {
		name        string
		environment string
		endpoint    string
		insecure    bool
		wantWarn    bool
	}{
		{"host port insecure in production", "production", "collector:4318", true, true},
		{"host port tls in production", "production", "collector:4318", false, false},
		{"http url in production", "production", "http://collector:4318", false, true},
		{"https url in production", "production", "https://collector:4318", true, false},
		{"http url outside production", "development", "http://collector:4318", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preserveGlobals(t)
			core, logs := observer.New(zap.WarnLevel)
			exp := &keepSpansExporter{mem: tracetest.NewInMemoryExporter()}
			tel, err := setup(context.Background(), Options{
				Enabled:     true,
				ServiceName: "test-svc",
				Environment: tc.environment,
				Endpoint:    tc.endpoint,
				Insecure:    tc.insecure,
				SampleRatio: 1,
				Logger:      zap.New(core),
			}, exp)
			if err != nil {
				t.Fatalf("setup: %v", err)
			}
			t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
			gotWarn := false
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, "明文 HTTP") {
					gotWarn = true
				}
			}
			if gotWarn != tc.wantWarn {
				t.Errorf("plaintext warn = %v, want %v (logs: %v)", gotWarn, tc.wantWarn, logs.All())
			}
		})
	}
}

func TestInstrumentRedisDoesNotRecordStatements(t *testing.T) {
	tel, exp := newTestTelemetry(t)
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	if err := tel.InstrumentRedis(client); err != nil {
		t.Fatalf("InstrumentRedis: %v", err)
	}

	const (
		key   = "app:code:13800000000"
		value = "123456"
	)
	if err := client.Set(context.Background(), key, value, time.Minute).Err(); err != nil {
		t.Fatalf("redis set: %v", err)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	var redisSpans int
	for _, span := range exp.mem.GetSpans() {
		if span.InstrumentationScope.Name != "github.com/redis/go-redis/extra/redisotel" {
			continue
		}
		redisSpans++
		for _, attr := range span.Attributes {
			if attr.Key == attribute.Key("db.statement") {
				t.Fatalf("redis span recorded db.statement = %q（验证码/令牌会泄漏）", attr.Value.AsString())
			}
			if attr.Value.Type() == attribute.STRING && strings.Contains(attr.Value.AsString(), value) {
				t.Fatalf("redis span attribute %s leaks command value %q", attr.Key, value)
			}
		}
	}
	if redisSpans == 0 {
		t.Fatal("expected at least one Redis span")
	}
}
