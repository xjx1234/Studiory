package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"backend/pkg/errcode"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func mustRateLimit(t *testing.T, fn func() (gin.HandlerFunc, error)) gin.HandlerFunc {
	t.Helper()
	mw, err := fn()
	if err != nil {
		t.Fatalf("unexpected rate limiter init error: %v", err)
	}
	return mw
}

func TestRateLimitByIP_AppliesToMountedGroupOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var hits int
	r := gin.New()
	r.GET("/health", func(c *gin.Context) {
		hits++
		c.Status(http.StatusOK)
	})
	public := r.Group("/api/v1/public", mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimit(2, nil, "test")
	}))
	public.GET("/ping", func(c *gin.Context) {
		hits++
		c.Status(http.StatusOK)
	})
	authed := r.Group("/api/v1/orders")
	authed.GET("", func(c *gin.Context) {
		hits++
		c.Status(http.StatusOK)
	})

	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/orders", nil)
		req.RemoteAddr = "1.2.3.4:1234"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("unmounted group should not be limited by IP limiter, request %d: %d", i+1, w.Code)
		}
	}
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.RemoteAddr = "1.2.3.4:1234"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("health should not be limited, request %d: %d", i+1, w.Code)
		}
	}
	if hits != 6 {
		t.Fatalf("expected 6 handler hits, got %d", hits)
	}

	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/public/ping", nil)
		req.RemoteAddr = "1.2.3.4:1234"
		r.ServeHTTP(w, req)
		if i < 2 && w.Code != http.StatusOK {
			t.Fatalf("public request %d: expected 200, got %d", i+1, w.Code)
		}
		if i == 2 && w.Code != http.StatusTooManyRequests {
			t.Fatalf("public request 3: expected 429, got %d", w.Code)
		}
	}
}

// TestAuthRateLimit_StricterAndSeparateBucket 登录/注册专用限流：
// 额度比公共桶小、键空间独立（scope=auth），登录与注册共用一个桶。
func TestAuthRateLimit_StricterAndSeparateBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	var hits int
	r := gin.New()
	// 只挂专用桶：确认它使用自己的 scope（auth），不写公共桶（ip）的键。
	r.Use(mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return AuthRateLimit(2, rdb, "test")
	}))
	for _, path := range []string{"/api/v1/auth/login", "/api/v1/auth/register"} {
		p := path
		r.POST(p, func(c *gin.Context) {
			hits++
			c.Status(http.StatusOK)
		})
	}

	do := func(path string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.RemoteAddr = "1.2.3.4:1234"
		r.ServeHTTP(w, req)
		return w.Code
	}

	// 两个端点共用额度：第 1、2 次通过（分别打 login / register），第 3 次必须 429。
	if code := do("/api/v1/auth/login"); code != http.StatusOK {
		t.Fatalf("login #1: expected 200, got %d", code)
	}
	if code := do("/api/v1/auth/register"); code != http.StatusOK {
		t.Fatalf("register #2: expected 200, got %d", code)
	}
	if code := do("/api/v1/auth/login"); code != http.StatusTooManyRequests {
		t.Fatalf("login #3: expected 429 (shared auth bucket), got %d", code)
	}
	if hits != 2 {
		t.Fatalf("expected 2 handler hits, got %d", hits)
	}

	// 换一个 IP 应该重新计数。
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	req.RemoteAddr = "5.6.7.8:1234"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("different IP should have its own bucket, got %d", w.Code)
	}

	// 键空间必须与公共桶（scope=ip）分开。
	keys, err := rdb.Keys(context.Background(), "test:limiter:*").Result()
	if err != nil {
		t.Fatalf("read redis keys: %v", err)
	}
	var sawAuth, sawIP bool
	for _, k := range keys {
		if strings.Contains(k, "limiter:auth") {
			sawAuth = true
		}
		if strings.Contains(k, "limiter:ip") {
			sawIP = true
		}
	}
	if !sawAuth {
		t.Fatalf("expected keys under limiter:auth, got %v", keys)
	}
	if sawIP {
		t.Fatalf("auth limiter must not write the public ip bucket, got keys %v", keys)
	}
}

func TestRateLimitByUser_UsesUserIDKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ContextKeyUserID, c.GetHeader("X-Test-User"))
		c.Next()
	})
	r.Use(mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimitByUser(2, nil, "test")
	}))
	r.GET("/api/v1/user/profile", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	do := func(user string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/user/profile", nil)
		req.Header.Set("X-Test-User", user)
		r.ServeHTTP(w, req)
		return w.Code
	}

	if code := do("user-a"); code != http.StatusOK {
		t.Fatalf("user-a first: %d", code)
	}
	if code := do("user-a"); code != http.StatusOK {
		t.Fatalf("user-a second: %d", code)
	}
	if code := do("user-a"); code != http.StatusTooManyRequests {
		t.Fatalf("user-a third: expected 429, got %d", code)
	}
	if code := do("user-b"); code != http.StatusOK {
		t.Fatalf("user-b should have separate bucket: %d", code)
	}
}

func TestRateLimitByUser_SkipsWhenUserIDMissingOrInvalid(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		switch c.GetHeader("X-Case") {
		case "missing":
			// 不设置 ContextKeyUserID
		case "wrong-type":
			c.Set(ContextKeyUserID, 42)
		case "empty":
			c.Set(ContextKeyUserID, "")
		}
		c.Next()
	})
	r.Use(mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimitByUser(1, nil, "test")
	}))
	r.GET("/api/v1/user/profile", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	for _, tc := range []string{"missing", "wrong-type", "empty"} {
		for i := 0; i < 3; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/user/profile", nil)
			req.Header.Set("X-Case", tc)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("case %s request %d: expected skip limiter (200), got %d", tc, i+1, w.Code)
			}
		}
	}
}

func TestRateLimit_DefaultPerMinuteAndRedisStore(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	// perMinute<=0 应回退到默认 120；rdb 非空走 Redis store。
	r := gin.New()
	r.Use(mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimit(0, rdb, "")
	}))
	r.GET("/api/v1/auth/ping", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/ping", nil)
	req.RemoteAddr = "9.9.9.9:1234"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with redis-backed limiter, got %d", w.Code)
	}
}

// TestRateLimit_NoLongerSkipsByPathPrefix 验证移除了路径前缀特判：
// 只要某个路由（即便是 /api/v1/user/*）显式挂载了 RateLimit(IP)，就必须严格按 IP 限流；
// 未挂载该中间件的探针/鉴权路由则不受其影响。
func TestRateLimit_NoLongerSkipsByPathPrefix(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var hits int
	handler := func(c *gin.Context) {
		hits++
		c.Status(http.StatusOK)
	}

	r := gin.New()
	for _, path := range []string{"/health", "/ready", "/metrics"} {
		r.GET(path, handler)
	}
	public := r.Group("/api/v1", mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimit(1, nil, "test")
	}))
	public.GET("/user-guide", handler)
	public.GET("/user/public-preview", handler)

	do := func(path string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "1.2.3.4:1234"
		r.ServeHTTP(w, req)
		return w.Code
	}

	for _, path := range []string{"/health", "/ready", "/metrics"} {
		for i := 0; i < 3; i++ {
			if code := do(path); code != http.StatusOK {
				t.Fatalf("%s request %d: infra path without limiter should pass, got %d", path, i+1, code)
			}
		}
	}

	// /api/v1/user/public-preview 也受 IP 限流管辖（perMinute=1），不再因前缀为 /api/v1/user 而跳过。
	if code := do("/api/v1/user/public-preview"); code != http.StatusOK {
		t.Fatalf("first public request: expected 200, got %d", code)
	}
	if code := do("/api/v1/user-guide"); code != http.StatusTooManyRequests {
		t.Fatalf("second public request sharing IP bucket: expected 429, got %d", code)
	}

	// 3 条 infra × 3 次 + 业务首次；被限流的第二次不会进入 handler。
	if want := 10; hits != want {
		t.Fatalf("expected %d handler hits, got %d", want, hits)
	}
}

// TestRateLimit_StoreErrorReturnsJSON503 Redis 掉线时限流中间件必须给出统一 JSON 信封。
// limiter 库默认 OnError 会 panic，被 Recovery 兜成「500 + 空 body」，客户端无法解析。
func TestRateLimit_StoreErrorReturnsJSON503(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	// 故意不挂 Recovery：中间件若 panic 会直接冒出 ServeHTTP，测试即失败。
	r := gin.New()
	r.Use(mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimit(100, rdb, "test")
	}))
	r.GET("/api/v1/auth/ping", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	do := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/ping", nil)
		req.RemoteAddr = "5.6.7.8:1234"
		r.ServeHTTP(w, req)
		return w
	}

	// 建立 Redis store（构造期预加载 Lua 脚本需要 Redis 在线）。
	if w := do(); w.Code != http.StatusOK {
		t.Fatalf("request with healthy redis: expected 200, got %d body=%s", w.Code, w.Body.String())
	}

	mr.Close()

	w := do()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("redis down: expected 503, got %d body=%s", w.Code, w.Body.String())
	}

	var body struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("redis down: body is not json: %v body=%s", err, w.Body.String())
	}
	if body.Code != errcode.ErrServiceUnavailable.Code {
		t.Fatalf("redis down: expected code %d, got %d body=%s",
			errcode.ErrServiceUnavailable.Code, body.Code, w.Body.String())
	}
}

type rateLimitFallbackRecorder struct {
	mu     sync.Mutex
	scopes []string
}

func (r *rateLimitFallbackRecorder) ObserveRateLimitFallback(scope string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scopes = append(r.scopes, scope)
}

// TestRateLimit_RedisUnavailableFallsBackWithObservation 构造期限流 store 不可用时，
// 仍要能服务（进程内限流），但必须通过观察者留下信号，不能再静默降级。
func TestRateLimit_RedisUnavailableFallsBackWithObservation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close() // 构造期预加载 Lua 脚本失败 → 走内存兜底

	recorder := &rateLimitFallbackRecorder{}
	r := gin.New()
	r.Use(mustRateLimit(t, func() (gin.HandlerFunc, error) {
		return RateLimit(100, rdb, "test", WithRateLimitFallbackObserver(recorder))
	}))
	r.GET("/api/v1/auth/ping", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/ping", nil)
	req.RemoteAddr = "9.9.9.9:1234"
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected memory fallback to keep serving, got %d body=%s", w.Code, w.Body.String())
	}
	if len(recorder.scopes) != 1 || recorder.scopes[0] != "ip" {
		t.Fatalf("expected one fallback event for scope ip, got %v", recorder.scopes)
	}
}

// failScriptLoadHook 模拟 Redis 连接与 PING 均正常，但 SCRIPT LOAD 被禁用或失败的场景
// （如 ACL 限制、只读副本/受限代理环境）。
type failScriptLoadHook struct {
	err error
}

func (h failScriptLoadHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h failScriptLoadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.EqualFold(cmd.Name(), "script") {
			cmd.SetErr(h.err)
			return h.err
		}
		return next(ctx, cmd)
	}
}

func (h failScriptLoadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestNewRateLimit_ScriptLoadFailureAfterPingSucceeds 重点回归：
// Redis PING 成功但 Lua 脚本加载失败时，严格模式必须返回错误，兼容模式必须打告警日志并降级。
func TestNewRateLimit_ScriptLoadFailureAfterPingSucceeds(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(failScriptLoadHook{err: context.DeadlineExceeded})

	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("precondition failed: PING should succeed, got %v", err)
	}

	t.Run("strict mode returns error across constructors", func(t *testing.T) {
		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)
		recorder := &rateLimitFallbackRecorder{}

		if _, err := RateLimit(60, rdb, "test",
			WithRateLimitStrictRedis(true),
			WithRateLimitLogger(logger),
			WithRateLimitFallbackObserver(recorder),
		); err == nil {
			t.Fatal("RateLimit strict mode: expected error when SCRIPT LOAD fails")
		}
		if _, err := RateLimitByUser(60, rdb, "test", WithRateLimitStrictRedis(true)); err == nil {
			t.Fatal("RateLimitByUser strict mode: expected error when SCRIPT LOAD fails")
		}
		if _, err := AuthRateLimit(20, rdb, "test", WithRateLimitStrictRedis(true)); err == nil {
			t.Fatal("AuthRateLimit strict mode: expected error when SCRIPT LOAD fails")
		}
		if len(recorder.scopes) != 0 {
			t.Fatalf("strict mode must abort instead of recording fallback, got %v", recorder.scopes)
		}
		if logs.Len() == 0 {
			t.Fatal("expected error log in strict mode")
		}
	})

	t.Run("non-strict mode logs error, records metric, and falls back to memory", func(t *testing.T) {
		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)
		recorder := &rateLimitFallbackRecorder{}

		mw, err := RateLimit(1, rdb, "test",
			WithRateLimitStrictRedis(false),
			WithRateLimitLogger(logger),
			WithRateLimitFallbackObserver(recorder),
		)
		if err != nil {
			t.Fatalf("non-strict mode: unexpected error %v", err)
		}
		if len(recorder.scopes) != 1 || recorder.scopes[0] != "ip" {
			t.Fatalf("expected fallback observation for ip, got %v", recorder.scopes)
		}
		if logs.Len() == 0 {
			t.Fatal("expected error log on fallback")
		}

		r := gin.New()
		r.Use(mw)
		r.GET("/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

		w1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req1.RemoteAddr = "10.1.2.3:1111"
		r.ServeHTTP(w1, req1)
		if w1.Code != http.StatusOK {
			t.Fatalf("first fallback request: got %d, want 200", w1.Code)
		}

		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req2.RemoteAddr = "10.1.2.3:1111"
		r.ServeHTTP(w2, req2)
		if w2.Code != http.StatusTooManyRequests {
			t.Fatalf("second fallback request should hit memory limit 429, got %d", w2.Code)
		}
	})
}
