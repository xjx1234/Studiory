package service

import (
	"bytes"
	"context"
	"testing"

	"backend/pkg/reqid"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestUserIDField_OmitsEmpty(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "op", errTest{}, UserIDField(""))

	if logs.Len() != 1 {
		t.Fatalf("expected 1 log, got %d", logs.Len())
	}
	for _, f := range logs.All()[0].Context {
		if f.Key == "user_id" {
			t.Fatal("user_id should be omitted when empty")
		}
	}
}

func TestUserIDField_IncludesValue(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "op", errTest{}, UserIDField("uid-1"))

	found := false
	for _, f := range logs.All()[0].Context {
		if f.Key == "user_id" && f.String == "uid-1" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected user_id=uid-1 in log context")
	}
}

type errTest struct{}

func (errTest) Error() string { return "boom" }

func TestActorUserIDField_OmitsEmpty(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "op", errTest{}, ActorUserIDField(""))

	for _, f := range logs.All()[0].Context {
		if f.Key == "actor_user_id" {
			t.Fatal("actor_user_id should be omitted when empty")
		}
	}
}

func TestActorUserIDField_IncludesValue(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "op", errTest{}, ActorUserIDField("admin-1"))

	found := false
	for _, f := range logs.All()[0].Context {
		if f.Key == "actor_user_id" && f.String == "admin-1" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected actor_user_id=admin-1 in log context")
	}
}

func TestTargetField_OmitsEmpty(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "op", errTest{}, TargetField(""))

	for _, f := range logs.All()[0].Context {
		if f.Key == "target" {
			t.Fatal("target should be omitted when empty")
		}
	}
}

func TestLogInternal_NilLoggerDoesNotPanic(t *testing.T) {
	var ls LogSupport // Logger 保持 nil：模拟未调用 SetLogger 的场景

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("LogInternal panicked with nil logger: %v", r)
		}
	}()
	ls.LogInternal(context.Background(), "op", errTest{}, UserIDField("uid-1"))
}

func TestLogInternal_NilErrorDoesNotLog(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "op", nil, UserIDField("uid-1"))

	if logs.Len() != 0 {
		t.Fatalf("expected no log entries when err is nil, got %d", logs.Len())
	}
}

// TestLogInternal_IncludesRequestIDFromContext service 日志要能从 ctx 拿到 request_id，
// 与 HTTP 访问日志按同一 id 对应。
func TestLogInternal_IncludesRequestIDFromContext(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)

	var ls LogSupport
	ls.SetLogger(zap.New(core))

	ctx := reqid.WithID(context.Background(), "req-42")
	ls.LogInternal(ctx, "op", errTest{})

	if logs.Len() != 1 {
		t.Fatalf("expected 1 log, got %d", logs.Len())
	}
	found := false
	for _, f := range logs.All()[0].Context {
		if f.Key == "request_id" && f.String == "req-42" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected request_id=req-42 in log context")
	}
}

func TestLogInternal_OmitsRequestIDWhenAbsent(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)

	var ls LogSupport
	ls.SetLogger(zap.New(core))

	ls.LogInternal(context.Background(), "op", errTest{})

	for _, f := range logs.All()[0].Context {
		if f.Key == "request_id" {
			t.Fatal("request_id should be omitted when ctx has none")
		}
	}
}

func TestSetLogger_UpdatesLogger(t *testing.T) {
	var ls LogSupport
	if ls.Logger != nil {
		t.Fatal("expected zero-value LogSupport to have nil Logger")
	}

	logger := zap.NewNop()
	ls.SetLogger(logger)
	if ls.Logger != logger {
		t.Fatal("SetLogger should update the embedded Logger field")
	}
}

func TestTargetField_IncludesValue(t *testing.T) {
	var buf bytes.Buffer
	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	core := zapcore.NewCore(enc, zapcore.AddSync(&buf), zapcore.ErrorLevel)
	logger := zap.New(core)

	var ls LogSupport
	ls.SetLogger(logger)
	ls.LogInternal(context.Background(), "SendCode", errTest{}, TargetField("13800138000"))

	// PII 脱敏后应为 138****8000，而非明文
	if !bytes.Contains(buf.Bytes(), []byte(`"target":"138****8000"`)) {
		t.Fatalf("log output = %s", buf.String())
	}
	// 确保明文不在日志中
	if bytes.Contains(buf.Bytes(), []byte(`"target":"13800138000"`)) {
		t.Fatalf("plaintext target leaked in log: %s", buf.String())
	}
}

// TestLogInternal_IncludesTraceID 启用追踪后，service 日志要带 trace_id/span_id，
// 与访问日志使用同一组字段名。
func TestLogInternal_IncludesTraceID(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)

	var ls LogSupport
	ls.SetLogger(zap.New(core))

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

	ls.LogInternal(ctx, "op", errTest{})

	if logs.Len() != 1 {
		t.Fatalf("expected 1 log, got %d", logs.Len())
	}
	fields := make(map[string]string, len(logs.All()[0].Context))
	for _, f := range logs.All()[0].Context {
		if f.Type == zapcore.StringType {
			fields[f.Key] = f.String
		}
	}
	if fields["trace_id"] != traceID.String() {
		t.Errorf("trace_id = %q, want %s", fields["trace_id"], traceID)
	}
	if fields["span_id"] != spanID.String() {
		t.Errorf("span_id = %q, want %s", fields["span_id"], spanID)
	}
}
