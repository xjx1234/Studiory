package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/http/middleware"
	"backend/pkg/errcode"
	"backend/pkg/resp"

	"github.com/gin-gonic/gin"
)

type testOrdersModule struct {
	auth      gin.HandlerFunc
	rateLimit gin.HandlerFunc
}

func (m testOrdersModule) Name() string { return "orders" }

func (m testOrdersModule) Register(v1 *gin.RouterGroup) error {
	rg := v1.Group("/orders", m.auth, m.rateLimit)
	rg.GET("", func(c *gin.Context) {
		resp.OK(c, gin.H{"ok": true})
	})
	return nil
}

type testUserGuideModule struct {
	publicRateLimit gin.HandlerFunc
}

func (m testUserGuideModule) Name() string { return "user-guide" }

func (m testUserGuideModule) Register(v1 *gin.RouterGroup) error {
	rg := v1.Group("/user-guide", m.publicRateLimit)
	rg.GET("", func(c *gin.Context) {
		resp.OK(c, gin.H{"guide": true})
	})
	return nil
}

// TestRateLimitRouteGrouping 固定路由分组限流契约：
//  1. 新增鉴权业务模块（如 /api/v1/orders）只消耗用户额度，不消耗 IP 额度；
//  2. 公开路由（如 /api/v1/user-guide、/api/v1/auth/send-code）按 IP 限流（且不被 /user 前缀误伤）；
//  3. 登录/注册/重置密码保留公共 IP + 专用 auth 双桶叠加；
//  4. /health、/ready、/metrics 不挂载任何限流中间件。
func TestRateLimitRouteGrouping(t *testing.T) {
	ts := newTestServices()

	publicRL, err := middleware.RateLimit(3, nil, "group-test")
	if err != nil {
		t.Fatalf("RateLimit() error = %v", err)
	}
	userRL, err := middleware.RateLimitByUser(2, nil, "group-test")
	if err != nil {
		t.Fatalf("RateLimitByUser() error = %v", err)
	}
	authRL, err := middleware.AuthRateLimit(2, nil, "group-test")
	if err != nil {
		t.Fatalf("AuthRateLimit() error = %v", err)
	}

	modules := append(
		newTestModulesWithRateLimits(ts, fakeAuthMiddleware, publicRL, authRL, userRL),
		testOrdersModule{auth: fakeAuthMiddleware, rateLimit: userRL},
		testUserGuideModule{publicRateLimit: publicRL},
	)

	deps := &Deps{
		Cfg: &config.Config{
			AppEnv:           "test",
			CORSAllowOrigins: []string{"*"},
		},
		Modules:        modules,
		MetricsHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
		ReadyChecks: []ReadyCheck{
			{Name: "noop", Check: func(context.Context) error { return nil }},
		},
	}

	r, err := NewRouter(deps)
	if err != nil {
		t.Fatalf("NewRouter() error = %v", err)
	}

	doReq := func(method, path, body, remoteIP, userID string) int {
		t.Helper()
		var reader *strings.Reader
		if body != "" {
			reader = strings.NewReader(body)
		} else {
			reader = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, reader)
		req.RemoteAddr = remoteIP + ":1234"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if userID != "" {
			req.Header.Set("X-Test-UserID", userID)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	const sharedNATIP = "203.0.113.10"

	// 1. /api/v1/orders：user-a 耗尽自己的用户额度（2 次通过、第 3 次 429）。
	if code := doReq(http.MethodGet, "/api/v1/orders", "", sharedNATIP, "user-a"); code != http.StatusOK {
		t.Fatalf("orders user-a #1: got %d, want 200", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/orders", "", sharedNATIP, "user-a"); code != http.StatusOK {
		t.Fatalf("orders user-a #2: got %d, want 200", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/orders", "", sharedNATIP, "user-a"); code != http.StatusTooManyRequests {
		t.Fatalf("orders user-a #3: got %d, want 429", code)
	}

	// 同 IP 的 user-b 仍拥有完整用户额度，且之前 user-a 也没消耗 sharedNATIP 的公开 IP 额度。
	if code := doReq(http.MethodGet, "/api/v1/orders", "", sharedNATIP, "user-b"); code != http.StatusOK {
		t.Fatalf("orders user-b #1: got %d, want 200", code)
	}

	// 2. 公开路由 /api/v1/user-guide 与 /api/v1/auth/send-code 共享 sharedNATIP 的公开 IP 桶（额度 3）：
	//    若 /api/v1/orders 刚才也走了 IP 限流，这里第 1 次就会直接 429。
	if code := doReq(http.MethodGet, "/api/v1/user-guide", "", sharedNATIP, ""); code != http.StatusOK {
		t.Fatalf("user-guide #1: got %d, want 200", code)
	}
	if code := doReq(http.MethodPost, "/api/v1/auth/send-code", `{"type":"sms","target":"13800138000"}`, sharedNATIP, ""); code != http.StatusOK {
		t.Fatalf("send-code #2: got %d, want 200", code)
	}

	// 3. 登录在另一个 IP 上验证公共 IP 桶(3) + auth 专用桶(2) 叠加生效：
	//    第 1、2 次通过（同时扣 2 次公共 IP 桶和 2 次 auth 桶），第 3 次触发 auth 桶 429，
	//    此时同 IP 的 user-guide 仍剩 1 次公共 IP 额度（第 3 次被 auth 桶拦下，未计入还是被公共桶拦？
	//    注意顺序是 PublicRateLimit -> AuthRateLimit，所以第 3 次 login 会先消耗公共桶第 3 个额度再进 AuthRateLimit，
	//    第 4 次 user-guide 也会 429）。我们改成先打 2 次 login 触发第 3 次 429，换一个独立 IP 测第 3 点更清晰。
	const loginIP = "203.0.113.20"
	loginBody := `{"grant_type":"password","account":"13800138000","password":"secret"}`
	if code := doReq(http.MethodPost, "/api/v1/auth/login", loginBody, loginIP, ""); code != http.StatusOK {
		t.Fatalf("login #1: got %d, want 200", code)
	}
	if code := doReq(http.MethodPost, "/api/v1/auth/login", loginBody, loginIP, ""); code != http.StatusOK {
		t.Fatalf("login #2: got %d, want 200", code)
	}
	// 第 3 次被 auth 专用桶（limit=2）拦截；由于 PublicRateLimit 在前，它也消耗了第 3 次公共 IP 额度。
	if code := doReq(http.MethodPost, "/api/v1/auth/login", loginBody, loginIP, ""); code != http.StatusTooManyRequests {
		t.Fatalf("login #3: got %d, want 429", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/user-guide", "", loginIP, ""); code != http.StatusTooManyRequests {
		t.Fatalf("user-guide after 3 public hits from loginIP: got %d, want 429", code)
	}

	// 另测“公共 IP 桶(3) 未满时，同一 IP 上前 2 次 login 已占满 auth 桶，换另一端 /send-code 在达到 3 次前仍能放行”：
	const mixedIP = "203.0.113.30"
	if code := doReq(http.MethodPost, "/api/v1/auth/login", loginBody, mixedIP, ""); code != http.StatusOK {
		t.Fatalf("mixedIP login #1: got %d, want 200", code)
	}
	if code := doReq(http.MethodPost, "/api/v1/auth/login", loginBody, mixedIP, ""); code != http.StatusOK {
		t.Fatalf("mixedIP login #2: got %d, want 200", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/user-guide", "", mixedIP, ""); code != http.StatusOK {
		t.Fatalf("mixedIP user-guide #3 (auth bucket full, public bucket still has 1 left): got %d, want 200", code)
	}
	// sharedNATIP 此时已用 2/3，第 3 次通过，第 4 次 429。
	if code := doReq(http.MethodGet, "/api/v1/user-guide", "", sharedNATIP, ""); code != http.StatusOK {
		t.Fatalf("sharedNATIP user-guide #3: got %d, want 200", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/user-guide", "", sharedNATIP, ""); code != http.StatusTooManyRequests {
		t.Fatalf("sharedNATIP user-guide #4: got %d, want 429", code)
	}

	// 4. 探针与监控端点在 sharedNATIP 已经被限流的情况下仍然全程 200。
	for _, infraPath := range []string{"/health", "/ready", "/metrics"} {
		for i := 0; i < 5; i++ {
			if code := doReq(http.MethodGet, infraPath, "", sharedNATIP, ""); code != http.StatusOK {
				t.Fatalf("%s #%d after IP exhausted: got %d, want 200", infraPath, i+1, code)
			}
		}
	}

	// 5. AuthModule 响应 429 时仍是统一 JSON 错误信封。
	req := httptest.NewRequest(http.MethodGet, "/api/v1/user-guide", nil)
	req.RemoteAddr = sharedNATIP + ":1234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"code":20003`) {
		t.Fatalf("expected 429 with code %d, got status=%d body=%s", errcode.ErrTooManyRequests.Code, w.Code, w.Body.String())
	}
}
