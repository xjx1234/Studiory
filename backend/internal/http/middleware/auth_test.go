package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/repo"
	"backend/internal/service/domainerr"

	"github.com/gin-gonic/gin"
)

func TestRequireRoleAllowsExpectedRole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.GET("/admin", func(c *gin.Context) {
		c.Set(ContextKeyUserRole, repo.RoleAdmin)
	}, RequireRole(repo.RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d", w.Code)
	}
}

func TestRequireRoleRejectsUnexpectedRole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.GET("/admin", func(c *gin.Context) {
		c.Set(ContextKeyUserRole, repo.RoleUser)
	}, RequireRole(repo.RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected status 403, got %d", w.Code)
	}
}

func TestRequireRoleRejectsMissingRole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.GET("/admin", RequireRole(repo.RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected status 401 when role missing, got %d", w.Code)
	}
}

func TestRequireRoleRejectsNonStringRole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.GET("/admin", func(c *gin.Context) {
		c.Set(ContextKeyUserRole, 123) // 错误类型：Auth 正常只会注入 string
	}, RequireRole(repo.RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected status 403 for non-string role, got %d", w.Code)
	}
}

// ── RequireRoleDB：敏感路由以数据库角色为准（ADR 0006）─────────────────────────

// newRoleDBRouter 构造一条最小链路：注入 uid/claim，再挂 RequireRoleDB。
func newRoleDBRouter(uid, claim string, lookup RoleLookup) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/admin", func(c *gin.Context) {
		if uid != "" {
			c.Set(ContextKeyUserID, uid)
		}
		if claim != "" {
			c.Set(ContextKeyUserRole, claim)
		}
	}, RequireRoleDB(lookup, repo.RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	return r
}

func serveRoleDB(t *testing.T, r *gin.Engine) int {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin", nil))
	return w.Code
}

func TestRequireRoleDB_AllowsWhenDatabaseRoleMatches(t *testing.T) {
	r := newRoleDBRouter("u-1", repo.RoleAdmin, func(context.Context, string) (string, error) {
		return repo.RoleAdmin, nil
	})
	if got := serveRoleDB(t, r); got != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", got)
	}
}

// TestRequireRoleDB_RejectsStaleClaim 降权后旧令牌（claim 仍是 admin）必须 403：
// 这是在吊销补偿完成前唯一的拦截手段。
func TestRequireRoleDB_RejectsStaleClaim(t *testing.T) {
	r := newRoleDBRouter("u-1", repo.RoleAdmin, func(context.Context, string) (string, error) {
		return repo.RoleUser, nil
	})
	if got := serveRoleDB(t, r); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", got)
	}
}

func TestRequireRoleDB_RejectsDisabledAccount(t *testing.T) {
	r := newRoleDBRouter("u-1", repo.RoleAdmin, func(context.Context, string) (string, error) {
		return "", domainerr.New(domainerr.CodeAccountDisabled, "disabled")
	})
	if got := serveRoleDB(t, r); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", got)
	}
}

// TestRequireRoleDB_FailsClosedOnLookupError DB 查询失败必须 500，
// 不能回退到「只看 claim」。
func TestRequireRoleDB_FailsClosedOnLookupError(t *testing.T) {
	r := newRoleDBRouter("u-1", repo.RoleAdmin, func(context.Context, string) (string, error) {
		return "", domainerr.New(domainerr.CodeInternal, "db down")
	})
	if got := serveRoleDB(t, r); got != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", got)
	}
}

func TestRequireRoleDB_RejectsNilLookup(t *testing.T) {
	r := newRoleDBRouter("u-1", repo.RoleAdmin, nil)
	if got := serveRoleDB(t, r); got != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (装配缺失必须响亮失败)", got)
	}
}

func TestRequireRoleDB_RejectsMissingUserID(t *testing.T) {
	r := newRoleDBRouter("", repo.RoleAdmin, func(context.Context, string) (string, error) {
		return repo.RoleAdmin, nil
	})
	if got := serveRoleDB(t, r); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}
