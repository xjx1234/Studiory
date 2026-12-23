package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/config"
	"backend/internal/http/middleware"
	"backend/internal/telemetry"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// ── 健康检查探针 ────────────────────────────────────────────────────────────

func TestRedisReadyCheck_NilClientReturnsError(t *testing.T) {
	check := redisReadyCheck(nil)
	if err := check(context.Background()); err == nil {
		t.Fatal("expected error when redis client is nil")
	}
}

func TestRedisReadyCheck_HealthyReturnsNil(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	check := redisReadyCheck(rdb)
	if err := check(context.Background()); err != nil {
		t.Fatalf("expected healthy redis to pass ready check, got: %v", err)
	}
}

func TestRedisReadyCheck_UnhealthyReturnsError(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	mr.Close() // 模拟 Redis 不可用

	check := redisReadyCheck(rdb)
	if err := check(context.Background()); err == nil {
		t.Fatal("expected error when redis is down")
	}
}

// ── 优雅关闭 ────────────────────────────────────────────────────────────────

func TestApp_Close_NilResourcesDoNotPanic(t *testing.T) {
	a := &App{}
	a.Close() // 不应 panic
}

func TestApp_Shutdown_NilServerStillClosesResources(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	a := &App{Logger: zap.NewNop(), Redis: rdb}
	if err := a.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := rdb.Ping(context.Background()).Err(); err == nil {
		t.Fatal("expected redis client to be closed after Shutdown")
	}
}

func TestApp_Shutdown_StopsServerAndClosesRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Handler: http.NewServeMux(), ReadHeaderTimeout: 5 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(ln) }()

	a := &App{Logger: zap.NewNop(), Redis: rdb, Server: server}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	// Serve() 必须以 http.ErrServerClosed 返回，这是 Server 已真正停止监听的权威信号
	// （直接探测端口是否可连接在时序上不稳定，容易产生偶发误报）。
	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve() error = %v, want http.ErrServerClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Serve() to return after Shutdown")
	}

	// Redis 已关闭。
	if err := rdb.Ping(context.Background()).Err(); err == nil {
		t.Fatal("expected redis client to be closed after Shutdown")
	}
}

// TestApp_Shutdown_LogsWarningButStillClosesResourcesOnTimeout 验证：
// 即便 HTTP Server 在 ctx 超时前未能完成关闭（比如还有慢请求在处理），
// Shutdown 也必须记录警告日志，并继续执行 Close() 释放 PG/Redis，
// 不能因为 Server.Shutdown 出错而“卡住”资源不释放。
func TestApp_Shutdown_LogsWarningButStillClosesResourcesOnTimeout(t *testing.T) {
	reqStarted := make(chan struct{})
	canceled := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		<-r.Context().Done()
		close(canceled)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(ln) }()
	defer func() { _ = server.Close() }()

	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-reqStarted // 等待请求真正进入 handler，确保连接处于 active（非 idle）状态

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)

	a := &App{Logger: logger, Server: server, Redis: rdb}

	// 传入一个已经过期的 ctx：由于还有一个 active 连接未结束，
	// Server.Shutdown 会在 ctx.Done() 触发时返回 context.DeadlineExceeded。
	shutdownCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if err := a.Shutdown(shutdownCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want deadline exceeded", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("forced close did not cancel active request")
	}

	if logs.Len() == 0 {
		t.Fatal("expected a warning log when Server.Shutdown times out")
	}
	if err := rdb.Ping(context.Background()).Err(); err == nil {
		t.Fatal("expected redis client to still be closed despite server shutdown timeout")
	}
}

// ── 启动流程（New）─────────────────────────────────────────────────────────

// TestNew_ReturnsErrorWhenPostgresUnreachable 验证启动失败时快速返回错误、不 panic，
// 无需真实数据库：连接一个保证拒绝连接的本地端口即可触发该分支。
func TestNew_ReturnsErrorWhenPostgresUnreachable(t *testing.T) {
	cfg := &config.Config{
		AppEnv:      "test",
		DatabaseURL: "postgres://user:pass@127.0.0.1:1/nonexistent?sslmode=disable&connect_timeout=1",
		RedisURL:    "redis://127.0.0.1:1/0",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	a, err := New(ctx, cfg, zap.NewNop())
	if err == nil {
		t.Fatal("expected error when postgres is unreachable")
	}
	if a != nil {
		t.Fatal("expected nil App on startup failure")
	}
}

type scriptFailHook struct {
	err error
}

func (h scriptFailHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h scriptFailHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.EqualFold(cmd.Name(), "script") {
			cmd.SetErr(h.err)
			return h.err
		}
		return next(ctx, cmd)
	}
}

func (h scriptFailHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestBuildRateLimitMiddlewares_StrictVsCompat 覆盖 app.New 限流装配链路：
// Redis PING 成功但 SCRIPT LOAD 失败时，严格模式报错拒绝启动，兼容模式打出告警并降级成功。
func TestBuildRateLimitMiddlewares_StrictVsCompat(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()
	rdb.AddHook(scriptFailHook{err: errors.New("ERR unknown command 'SCRIPT'")})

	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("PING should succeed before testing script failure: %v", err)
	}

	baseCfg := &config.Config{
		RedisKeyPrefix:         "app",
		RateLimitPerMinute:     60,
		RateLimitUserPerMinute: 120,
		RateLimitAuthPerMinute: 20,
	}

	t.Run("strict mode rejects startup", func(t *testing.T) {
		cfg := *baseCfg
		cfg.RateLimitRedisStrict = true

		core, logs := observer.New(zap.ErrorLevel)
		pub, usr, auth, err := buildRateLimitMiddlewares(&cfg, rdb,
			middleware.WithRateLimitLogger(zap.New(core)),
			middleware.WithRateLimitStrictRedis(cfg.RateLimitRedisStrict),
		)
		if err == nil {
			t.Fatal("expected buildRateLimitMiddlewares to fail in strict mode when SCRIPT LOAD fails")
		}
		if pub != nil || usr != nil || auth != nil {
			t.Fatal("expected nil middlewares on strict mode error")
		}
		if logs.Len() == 0 {
			t.Fatal("expected error log in strict mode")
		}
	})

	t.Run("compat mode logs error and falls back", func(t *testing.T) {
		cfg := *baseCfg
		cfg.RateLimitRedisStrict = false

		core, logs := observer.New(zap.ErrorLevel)
		pub, usr, auth, err := buildRateLimitMiddlewares(&cfg, rdb,
			middleware.WithRateLimitLogger(zap.New(core)),
			middleware.WithRateLimitStrictRedis(cfg.RateLimitRedisStrict),
		)
		if err != nil {
			t.Fatalf("compat mode unexpected error: %v", err)
		}
		if pub == nil || usr == nil || auth == nil {
			t.Fatal("expected non-nil middlewares in compat mode")
		}
		if logs.Len() < 3 {
			t.Fatalf("expected error logs for all 3 scopes, got %d", logs.Len())
		}
	})
}

func TestBuildOAuthVerifier_NilAndDisabledTelemetry(t *testing.T) {
	cfg := &config.Config{OAuthDevMode: true}
	if v := buildOAuthVerifier(cfg, zap.NewNop(), nil); v == nil {
		t.Fatal("expected non-nil verifier with nil telemetry")
	}
	disabledTel, err := telemetry.Setup(context.Background(), telemetry.Options{Enabled: false})
	if err != nil {
		t.Fatalf("telemetry.Setup(disabled): %v", err)
	}
	if v := buildOAuthVerifier(cfg, zap.NewNop(), disabledTel); v == nil {
		t.Fatal("expected non-nil verifier with disabled telemetry")
	}
}

func TestBuildTokenIssuer_SupportsKeyRotation(t *testing.T) {
	cfg := &config.Config{
		JWTActiveKID:       "k2",
		JWTKeys:            map[string]string{"k1": "k1-secret-32-bytes-minimum-len!!", "k2": "k2-secret-32-bytes-minimum-len!!"},
		JWTAccessTokenTTL:  time.Hour,
		JWTRefreshTokenTTL: 24 * time.Hour,
	}
	issuer, err := buildTokenIssuer(cfg)
	if err != nil {
		t.Fatalf("buildTokenIssuer: %v", err)
	}
	if issuer.ActiveKeyID() != "k2" {
		t.Fatalf("ActiveKeyID() = %q, want k2", issuer.ActiveKeyID())
	}
}

func TestBuildTokenIssuer_RollingKeyMigration(t *testing.T) {
	const (
		oldKey = "original-signing-key-for-rotation-test"
		newKey = "replacement-key-for-rotation-test"
	)
	build := func(active string, keys map[string]string, legacySecret string) *auth.TokenIssuer {
		t.Helper()
		issuer, err := buildTokenIssuer(&config.Config{
			JWTSecret:          legacySecret,
			JWTActiveKID:       active,
			JWTKeys:            keys,
			JWTAccessTokenTTL:  time.Hour,
			JWTRefreshTokenTTL: 24 * time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		return issuer
	}
	issue := func(issuer *auth.TokenIssuer) *auth.TokenPair {
		t.Helper()
		pair, err := issuer.IssueTokenPair("user", "user", "session")
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	verify := func(issuer *auth.TokenIssuer, pair *auth.TokenPair) {
		t.Helper()
		if _, err := issuer.ParseAccessToken(pair.AccessToken); err != nil {
			t.Fatalf("access token rejected by issuer with active kid %q: %v", issuer.ActiveKeyID(), err)
		}
		if _, err := issuer.ParseRefreshToken(pair.RefreshToken); err != nil {
			t.Fatalf("refresh token rejected by issuer with active kid %q: %v", issuer.ActiveKeyID(), err)
		}
	}

	// 第一阶段预装新密钥，但所有实例仍用旧 kid 签发；单密钥和密钥环实例可混用。
	single := build("", nil, oldKey)
	ring := map[string]string{auth.DefaultKeyID: oldKey, "k2": newKey}
	prepared := build(auth.DefaultKeyID, ring, oldKey)
	oldPair := issue(single)
	preparedPair := issue(prepared)
	verify(prepared, oldPair)
	verify(single, preparedPair)

	// 第二阶段滚动切换签发，已预装新密钥的旧实例也能验签新票。
	rotated := build("k2", ring, oldKey)
	newPair := issue(rotated)
	verify(prepared, newPair)
	verify(rotated, oldPair)

	// 第三阶段移除旧 kid，旧 access / refresh 都要被拒绝，新票继续可用。
	retired := build("k2", map[string]string{"k2": newKey}, "")
	if _, err := retired.ParseAccessToken(oldPair.AccessToken); !errors.Is(err, auth.ErrUnknownKeyID) {
		t.Fatalf("retired access key accepted: %v", err)
	}
	if _, err := retired.ParseRefreshToken(oldPair.RefreshToken); !errors.Is(err, auth.ErrUnknownKeyID) {
		t.Fatalf("retired refresh key accepted: %v", err)
	}
	verify(retired, newPair)
}
