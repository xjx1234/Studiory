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
