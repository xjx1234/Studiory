//go:build integration

// 集成测试：用 testcontainers 起临时 PostgreSQL 与 MySQL 各一个 + miniredis，
// 验证 app.New() 的完整启动流程（数据库/Redis 连接 → Repo/Service 装配 → 路由构建）
// 与健康检查端到端行为。两种驱动跑同一条链路（G4：MySQL app 启动/ready/shutdown）。
//
// 运行方式（需要本机有 Docker）：
//
//	go test -tags=integration ./internal/app/...
//
// 不带 -tags=integration 时本文件不参与编译，普通单测与 CI 主测试任务不受影响。
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/internal/config"
	factory "backend/internal/repo/factory"
	"backend/internal/testutil/integration"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func integrationTestConfig(driver, databaseURL, redisURL string) *config.Config {
	return &config.Config{
		AppEnv:                  "test",
		DBDriver:                driver,
		ServerAddr:              ":0",
		ServerReadHeaderTimeout: 5 * time.Second,
		ServerReadTimeout:       15 * time.Second,
		ServerWriteTimeout:      30 * time.Second,
		ServerIdleTimeout:       120 * time.Second,
		DatabaseURL:             databaseURL,
		// T2-4 验收：单池后 DB_MAX_CONNS=1 也必须能启动（双池时代要求 >= 2）；
		// 两种驱动同口径（MySQL 即 MaxOpenConns=1 / MaxIdleConns=1）。
		DBMaxConns:             1,
		DBMinConns:             1,
		RedisURL:               redisURL,
		RedisKeyPrefix:         "app-it",
		JWTSecret:              "app-integration-test-secret",
		JWTAccessTokenTTL:      time.Hour,
		JWTRefreshTokenTTL:     168 * time.Hour,
		AuthMockCodeEnabled:    true,
		AuthMultiDeviceEnabled: true,
		OAuthDevMode:           true,
		OAuthProviders:         []string{"wechat", "apple", "google"},
		LogLevel:               "error",
		LogFormat:              "json",
		RateLimitPerMinute:     1000,
		RateLimitUserPerMinute: 1000,
		// 登录/注册专用桶也放开：同一测试进程会反复打 /auth/login 与 /auth/register。
		RateLimitAuthPerMinute: 1000,
		MetricsEnabled:         false,
		CORSAllowOrigins:       []string{"http://localhost:5173"},
		CORSAllowCredentials:   true,
	}
}

type readyResponse struct {
	Code int `json:"code"`
	Data struct {
		Status string `json:"status"`
		Checks []struct {
			Name string `json:"name"`
			OK   bool   `json:"ok"`
		} `json:"checks"`
	} `json:"data"`
}

func doReadyRequest(router *gin.Engine, path string) (*httptest.ResponseRecorder, readyResponse) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	var body readyResponse
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &body)
	}
	return w, body
}

// TestNew_StartupHealthCheckAndShutdown 在两种驱动上各跑一遍完整链路：
//  1. app.New() 成功装配所有资源（数据库/Redis/Router/Server）；
//  2. /health 与 /ready 在依赖健康时返回成功；
//  3. Redis 故障时 /ready 正确探测到并返回 503；
//  4. Shutdown 后数据库/Redis 连接均被释放。
func TestNew_StartupHealthCheckAndShutdown(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("postgres", func(t *testing.T) {
		pgEnv := integration.MustStartPostgres(context.Background(), t)
		t.Cleanup(func() { pgEnv.Close(context.Background()) })
		testAppStartupChain(t, factory.DriverPostgres, pgEnv.DSN)
	})
	t.Run("mysql", func(t *testing.T) {
		mysqlEnv := integration.MustStartMySQL(context.Background(), t)
		t.Cleanup(func() { mysqlEnv.Close(context.Background()) })
		testAppStartupChain(t, factory.DriverMySQL, mysqlEnv.DSN)
	})
}

func testAppStartupChain(t *testing.T, driver, databaseURL string) {
	t.Helper()

	ctx := context.Background()

	mr := miniredis.RunT(t)

	cfg := integrationTestConfig(driver, databaseURL, "redis://"+mr.Addr()+"/0")

	a, err := New(ctx, cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if a.SQLDB == nil || a.Redis == nil || a.Router == nil || a.Server == nil || a.Store == nil {
		t.Fatalf("expected fully wired App, got %+v", a)
	}

	t.Run("health endpoint reports ok", func(t *testing.T) {
		w, body := doReadyRequest(a.Router, "/health")
		if w.Code != http.StatusOK || body.Code != 0 {
			t.Fatalf("/health: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
		}
	})

	t.Run("ready endpoint reports ready when dependencies are healthy", func(t *testing.T) {
		w, body := doReadyRequest(a.Router, "/ready")
		if w.Code != http.StatusOK || body.Code != 0 {
			t.Fatalf("/ready: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
		}
	})

	t.Run("silent Redis respects shared readiness deadline and recovers", func(t *testing.T) {
		// 保留连接且吞掉 PING 的响应；直接断连不会走阻塞读路径。
		mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool { return cmd == "PING" })
		start := time.Now()
		w, body := doReadyRequest(a.Router, "/ready")
		elapsed := time.Since(start)
		mr.Server().SetPreHook(nil)
		if w.Code != http.StatusServiceUnavailable || body.Code != 50002 || body.Data.Status != "unready" {
			t.Fatalf("unexpected /ready: %s", w.Body)
		}
		checks := body.Data.Checks
		if len(checks) != 2 || checks[0].Name != driver || !checks[0].OK || checks[1].Name != "Redis" || checks[1].OK {
			t.Fatalf("wrong readiness details: %+v", checks)
		}
		if elapsed > 2500*time.Millisecond {
			t.Fatalf("/ready exceeded 2s budget + scheduling margin: %s", elapsed)
		}
		if w, body := doReadyRequest(a.Router, "/ready"); w.Code != http.StatusOK || body.Code != 0 {
			t.Fatalf("redis did not recover: %s", w.Body)
		}
	})

	t.Run("ready endpoint reports failure when redis is down", func(t *testing.T) {
		mr.Close()

		w, body := doReadyRequest(a.Router, "/ready")
		if w.Code == http.StatusOK || body.Code == 0 {
			t.Fatalf("/ready: expected failure while redis is down, got http=%d code=%d body=%s",
				w.Code, body.Code, w.Body.String())
		}
	})

	t.Run("shutdown releases database and redis connections", func(t *testing.T) {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.Shutdown(shutdownCtx); err != nil {
			t.Fatal(err)
		}

		if err := a.SQLDB.PingContext(context.Background()); err == nil {
			t.Fatal("expected database pool to be closed after Shutdown")
		}
		if err := a.Redis.Ping(context.Background()).Err(); err == nil {
			t.Fatal("expected redis client to be closed after Shutdown")
		}
	})
}
