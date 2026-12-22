package http

import (
	"context"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/openapi"
	"backend/pkg/errcode"

	"github.com/gin-gonic/gin"
)

func TestOpenAPILoginErrorResponses(t *testing.T) {
	doc, err := openapi.LoadDocument(openapiSpecPath(t))
	if err != nil {
		t.Fatal(err)
	}
	login := doc.Paths.Value("/api/v1/auth/login")
	if login == nil || login.Post == nil || login.Post.Responses == nil {
		t.Fatal("missing login responses")
	}
	for _, want := range []*errcode.Error{errcode.ErrInvalidCredentials, errcode.ErrInvalidToken, errcode.ErrInternal} {
		ref := login.Post.Responses.Status(want.HTTPStatus)
		if ref == nil || ref.Value == nil || ref.Value.Description == nil ||
			!strings.Contains(*ref.Value.Description, strconv.Itoa(want.Code)) || !strings.Contains(*ref.Value.Description, want.MsgID) {
			t.Errorf("login response %d must document %d %s", want.HTTPStatus, want.Code, want.MsgID)
		}
	}
}

func TestOpenAPIContractMatchesRouter(t *testing.T) {
	r := newContractRouter(t)

	doc, err := openapi.LoadDocument(openapiSpecPath(t))
	if err != nil {
		t.Fatalf("LoadDocument() error = %v", err)
	}

	docOps := openapi.OperationsFromDocument(doc)
	routerOps := openapi.OperationsFromRoutes(ginRoutes(r),
		[]string{"/metrics"}, // Prometheus 端点 intentionally 不写入 OpenAPI
		nil,
	)

	onlyDoc, onlyRouter := openapi.CompareOperations(docOps, routerOps)
	if len(onlyDoc) > 0 {
		t.Errorf("operations documented in openapi.yaml but missing in router:\n  %s", strings.Join(onlyDoc, "\n  "))
	}
	if len(onlyRouter) > 0 {
		t.Errorf("router operations missing in openapi.yaml:\n  %s", strings.Join(onlyRouter, "\n  "))
	}
}

// newContractRouter 构建与生产一致的路由表（含 /metrics），用于 OpenAPI 契约校验。
func newContractRouter(t *testing.T) *gin.Engine {
	t.Helper()

	ts := newTestServices()

	deps := &Deps{
		Cfg:            &config.Config{AppEnv: "test", CORSAllowOrigins: []string{"*"}},
		Modules:        newTestModules(ts, fakeAuthMiddleware, func(c *gin.Context) { c.Next() }),
		MetricsHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		ReadyChecks: []ReadyCheck{
			{Name: "noop", Check: func(context.Context) error { return nil }},
		},
	}

	r, err := NewRouter(deps)
	if err != nil {
		t.Fatalf("NewRouter() error = %v", err)
	}
	return r
}

func ginRoutes(r *gin.Engine) []openapi.RouteInfo {
	raw := r.Routes()
	routes := make([]openapi.RouteInfo, len(raw))
	for i, route := range raw {
		routes[i] = openapi.RouteInfo{Method: route.Method, Path: route.Path}
	}
	return routes
}

func openapiSpecPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// backend/internal/http/*_test.go -> repo root
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	return filepath.Join(root, "docs", "api", "openapi.yaml")
}
