package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap/zapcore"
)

func TestAccessLogFields_RequestIDAndUserID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/user/profile", nil)
	c.Request.Header.Set("X-Request-Id", "req-abc")

	requestid.New()(c)
	c.Set(ContextKeyUserID, "user-123")

	fields := AccessLogFields(c)
	got := fieldMap(fields)

	if got["request_id"] != "req-abc" {
		t.Fatalf("request_id: got %q", got["request_id"])
	}
	if got["user_id"] != "user-123" {
		t.Fatalf("user_id: got %q", got["user_id"])
	}
}

func TestAccessLogFields_OmitsEmptyUserID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/health", nil)
	requestid.New()(c)

	fields := AccessLogFields(c)
	got := fieldMap(fields)

	if got["request_id"] == "" {
		t.Fatal("expected request_id")
	}
	if _, ok := got["user_id"]; ok {
		t.Fatal("user_id should be omitted for unauthenticated requests")
	}
	if _, ok := got["trace_id"]; ok {
		t.Fatal("trace_id should be omitted when no span in context")
	}
}

func TestAccessLogFields_IncludesTraceIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatalf("parse trace id: %v", err)
	}
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatalf("parse span id: %v", err)
	}
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	}))

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/todos", nil).WithContext(ctx)
	requestid.New()(c)

	got := fieldMap(AccessLogFields(c))
	if got["trace_id"] != traceID.String() {
		t.Errorf("trace_id = %q, want %s", got["trace_id"], traceID)
	}
	if got["span_id"] != spanID.String() {
		t.Errorf("span_id = %q, want %s", got["span_id"], spanID)
	}
}

func fieldMap(fields []zapcore.Field) map[string]string {
	out := make(map[string]string, len(fields))
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range fields {
		f.AddTo(enc)
	}
	for k, v := range enc.Fields {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}
