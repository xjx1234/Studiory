package telemetry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/outbounderr"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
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
	baseRT := &http.Transport{}
	if got := tel.OAuthHTTPTransport("google", baseRT); got != baseRT {
		t.Error("OAuthHTTPTransport() did not pass through base when disabled")
	}
	if got := tel.OAuthHTTPTransport("google", nil); got != http.DefaultTransport {
		t.Error("OAuthHTTPTransport(nil) did not return http.DefaultTransport when disabled")
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown() = %v, want nil", err)
	}

	var nilTel *Telemetry
	if nilTel.Enabled() {
		t.Error("nil Telemetry reported enabled")
	}
	if got := nilTel.OAuthHTTPTransport("wechat", baseRT); got != baseRT {
		t.Error("nil Telemetry OAuthHTTPTransport() did not pass through base")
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

func assertSpanHasNoSecret(t *testing.T, span tracetest.SpanStub, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(span.Name, secret) {
			t.Fatalf("span name %q leaks secret %q", span.Name, secret)
		}
		if strings.Contains(span.Status.Description, secret) {
			t.Fatalf("span status description %q leaks secret %q", span.Status.Description, secret)
		}
		for _, attr := range span.Attributes {
			key := string(attr.Key)
			if key == "url.full" || key == "url.query" || key == "http.url" {
				t.Fatalf("span recorded forbidden attribute %s=%v", key, attr.Value.AsInterface())
			}
			if attr.Value.Type() == attribute.STRING && strings.Contains(attr.Value.AsString(), secret) {
				t.Fatalf("span attribute %s=%q leaks secret %q", key, attr.Value.AsString(), secret)
			}
		}
		for _, ev := range span.Events {
			if strings.Contains(ev.Name, secret) {
				t.Fatalf("span event name %q leaks secret %q", ev.Name, secret)
			}
			for _, attr := range ev.Attributes {
				if attr.Value.Type() == attribute.STRING && strings.Contains(attr.Value.AsString(), secret) {
					t.Fatalf("span event %s attr %s=%q leaks secret %q", ev.Name, attr.Key, attr.Value.AsString(), secret)
				}
			}
		}
	}
}

func TestOAuthHTTPTransportRedactsTokensAndHeaders(t *testing.T) {
	const (
		secretToken    = "super-secret-oauth-token-12345"
		secretUserInfo = "client-secret-pw"
	)

	t.Run("success does not leak query tokens or inject traceparent", func(t *testing.T) {
		tel, exp := newTestTelemetry(t)
		var sawTraceparent string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawTraceparent = r.Header.Get("traceparent")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client := &http.Client{
			Transport: tel.OAuthHTTPTransport("google", srv.Client().Transport),
		}
		ctx, parentSpan := tel.provider.Tracer("test").Start(context.Background(), "login")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/tokeninfo?id_token="+secretToken+"#frag", nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do: %v", err)
		}
		_ = resp.Body.Close()
		parentSpan.End()

		if err := tel.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if sawTraceparent != "" {
			t.Fatalf("unexpected traceparent sent to third-party OAuth server: %q", sawTraceparent)
		}

		var found bool
		for _, span := range exp.mem.GetSpans() {
			if span.InstrumentationScope.Name != oauthTracerName {
				continue
			}
			found = true
			if span.Name != "oauth.google GET" {
				t.Errorf("span name = %q, want %q", span.Name, "oauth.google GET")
			}
			if span.SpanKind != trace.SpanKindClient {
				t.Errorf("span kind = %v, want client", span.SpanKind)
			}
			assertSpanHasNoSecret(t, span, secretToken, secretUserInfo)

			attrs := make(map[attribute.Key]attribute.Value, len(span.Attributes))
			for _, a := range span.Attributes {
				attrs[a.Key] = a.Value
			}
			if got := attrs[attribute.Key("oauth.provider")].AsString(); got != "google" {
				t.Errorf("oauth.provider = %q, want google", got)
			}
			if got := attrs[attribute.Key("url.path")].AsString(); got != "/tokeninfo" {
				t.Errorf("url.path = %q, want /tokeninfo", got)
			}
			if got := attrs[attribute.Key("http.response.status_code")].AsInt64(); got != http.StatusOK {
				t.Errorf("status_code = %d, want 200", got)
			}
		}
		if !found {
			t.Fatal("expected OAuth client span")
		}
	})

	t.Run("non-2xx status records Error status and status code without leaking query tokens", func(t *testing.T) {
		tel, exp := newTestTelemetry(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer srv.Close()

		client := &http.Client{
			Transport: tel.OAuthHTTPTransport("apple", srv.Client().Transport),
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/auth/keys?access_token="+secretToken, nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do: %v", err)
		}
		_ = resp.Body.Close()

		if err := tel.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}

		var found bool
		for _, span := range exp.mem.GetSpans() {
			if span.InstrumentationScope.Name != oauthTracerName {
				continue
			}
			found = true
			if span.Status.Code != codes.Error {
				t.Errorf("span status code = %v, want Error", span.Status.Code)
			}
			assertSpanHasNoSecret(t, span, secretToken, secretUserInfo)

			attrs := make(map[attribute.Key]attribute.Value, len(span.Attributes))
			for _, a := range span.Attributes {
				attrs[a.Key] = a.Value
			}
			if got := attrs[attribute.Key("oauth.provider")].AsString(); got != "apple" {
				t.Errorf("oauth.provider = %q, want apple", got)
			}
			if got := attrs[attribute.Key("http.response.status_code")].AsInt64(); got != http.StatusBadRequest {
				t.Errorf("status_code = %d, want 400", got)
			}
		}
		if !found {
			t.Fatal("expected OAuth client span on 400 status")
		}
	})

	t.Run("transport failure sanitizes url error in span and returned error", func(t *testing.T) {
		tel, exp := newTestTelemetry(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		// 构造同时携带 userinfo 与 query token 的地址，验证失败时双方都被剥离。
		targetURL := strings.Replace(closedURL, "http://", "http://user:"+secretUserInfo+"@", 1) +
			"/sns/userinfo?access_token=" + secretToken + "&openid=wx-1"

		client := &http.Client{
			Transport: tel.OAuthHTTPTransport("wechat", nil),
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetURL, nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		// 直接调用 RoundTrip 验证适配器本身返回的 error 也不含敏感信息；
		// stdlib http.Client.Do 在 RoundTrip 返回后还会用 req.URL 重包一层 *url.Error，这层由 internal/oauth 调用 outbounderr.Sanitize 处理。
		resp, rtErr := client.Transport.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if rtErr == nil {
			t.Fatal("expected transport error against closed server")
		}
		if strings.Contains(rtErr.Error(), secretToken) || strings.Contains(rtErr.Error(), secretUserInfo) {
			t.Fatalf("RoundTrip error leaked secret: %q", rtErr.Error())
		}
		if doResp, doErr := client.Do(req); doErr != nil {
			sanitized := outbounderr.Sanitize(doErr)
			if strings.Contains(sanitized.Error(), secretToken) || strings.Contains(sanitized.Error(), secretUserInfo) {
				t.Fatalf("outbounderr.Sanitize leaked secret: %q", sanitized.Error())
			}
		} else if doResp != nil {
			_ = doResp.Body.Close()
		}

		if err := tel.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}

		var found bool
		for _, span := range exp.mem.GetSpans() {
			if span.InstrumentationScope.Name != oauthTracerName {
				continue
			}
			found = true
			if span.Status.Code != codes.Error {
				t.Errorf("span status code = %v, want Error", span.Status.Code)
			}
			if len(span.Events) == 0 {
				t.Error("expected recorded error event on span")
			}
			assertSpanHasNoSecret(t, span, secretToken, secretUserInfo)
		}
		if !found {
			t.Fatal("expected OAuth client span on failure")
		}
	})

	t.Run("arbitrary credential text in underlying error is dropped from span events and status", func(t *testing.T) {
		tel, exp := newTestTelemetry(t)
		const rawLeak = "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken + "&bad=%"
		leakRT := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New(`failed to parse Location header "` + rawLeak + `": invalid URL escape`)
		})

		client := &http.Client{
			Transport: tel.OAuthHTTPTransport("google", leakRT),
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://oauth2.googleapis.com/tokeninfo?id_token="+secretToken, nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		resp, rtErr := client.Transport.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if rtErr == nil {
			t.Fatal("expected RoundTrip error")
		}
		if strings.Contains(rtErr.Error(), secretToken) {
			t.Fatalf("RoundTrip error leaked credential: %q", rtErr.Error())
		}

		if err := tel.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}

		var checked int
		for _, span := range exp.mem.GetSpans() {
			if span.InstrumentationScope.Name != oauthTracerName {
				continue
			}
			checked++
			if span.Status.Description != outbounderr.CategoryRedirect {
				t.Errorf("span status description = %q, want %q", span.Status.Description, outbounderr.CategoryRedirect)
			}
			assertSpanHasNoSecret(t, span, secretToken, rawLeak)
		}
		if checked != 1 {
			t.Fatalf("expected 1 OAuth span, got %d", checked)
		}
	})
}

func TestOAuthHTTPTransportErrorEventRecordsOnlyCategory(t *testing.T) {
	const marker = "synthetic-credential-in-error-path"
	tel, exp := newTestTelemetry(t)
	rt := tel.OAuthHTTPTransport("google", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{
			Op:  "Get",
			URL: "https://example.invalid/" + marker,
			Err: context.DeadlineExceeded,
		}
	}))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.invalid/tokeninfo", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the caller error to preserve deadline semantics, got %v", err)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	spans := exp.mem.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("expected one client span, got %d", len(spans))
	}
	span := spans[0]
	assertSpanHasNoSecret(t, span, marker)
	if span.Status.Code != codes.Error || span.Status.Description != outbounderr.CategoryTimeout {
		t.Errorf("span status = %+v, want Error / %s", span.Status, outbounderr.CategoryTimeout)
	}
	if len(span.Events) != 1 || span.Events[0].Name != "exception" {
		t.Fatalf("expected one exception event, got %d event(s)", len(span.Events))
	}
	var message string
	for _, attr := range span.Events[0].Attributes {
		if attr.Key == "exception.message" {
			message = attr.Value.AsString()
		}
	}
	if message != outbounderr.CategoryTimeout {
		t.Errorf("exception.message must be the fixed category %q", outbounderr.CategoryTimeout)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
