package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"backend/internal/auth"
	"backend/internal/openapi"
	"backend/internal/repo"
	adminservice "backend/internal/service/admin"
	todoservice "backend/internal/service/todo"
	userservice "backend/internal/service/user"
	"backend/pkg/pagination"
	"backend/pkg/resp"

	"github.com/getkin/kin-openapi/openapi3"
	// scaffold:service-imports
)

const contractUUID = "11111111-1111-4111-8111-111111111111"

// schemaCase 把一个文档操作映射到 Go 请求/响应类型；cases 表与文档操作集合必须完全一致。
type schemaCase struct {
	name         string
	method       string
	template     string
	query        string
	queryParams  []string // 样例请求使用的查询参数名，须与文档声明的集合一致
	headers      []string
	requestType  reflect.Type
	payloads     []map[string]any
	responseType reflect.Type
	dataNull     bool
}

// TestOpenAPISchemaMatchesHandlers 把契约检查从「方法 + 路径」推进到「schema 级」，
// 并覆盖文档中的全部操作：
//
//  1. 每个操作的 requestBody schema 与 Go 请求 DTO 双向核对：属性名集合、
//     required 与 binding:"required"、字段类型、oneof 枚举（集合相等），
//     且 binding 的 min/max/len 必须与文档 minLength/maxLength 一致；
//  2. 文档认可的代表性请求满足自身 schema，且能通过真实路由（HTTP 200 且业务码 0）；
//  3. 200 响应 JSON 通过文档 schema 校验，data schema 与 Go 响应结构体（含嵌套
//     对象与数组）双向核对属性名、required 与类型；
//  4. cases 与文档操作集合互相覆盖：新增/删除接口不同步这里会失败。
func TestOpenAPISchemaMatchesHandlers(t *testing.T) {
	doc, err := openapi.LoadDocument(openapiSpecPath(t))
	if err != nil {
		t.Fatalf("LoadDocument() error = %v", err)
	}
	r, _ := newTestServer(t)

	cases := []schemaCase{
		// scaffold:schema-cases
		{
			name:         "health",
			method:       http.MethodGet,
			template:     "/health",
			responseType: reflect.TypeOf(healthData{}),
		},
		{
			name:         "ready",
			method:       http.MethodGet,
			template:     "/ready",
			responseType: reflect.TypeOf(readyData{}),
		},
		{
			name:        "register",
			method:      http.MethodPost,
			template:    "/api/v1/auth/register",
			requestType: reflect.TypeOf(RegisterReq{}),
			payloads: []map[string]any{
				{"grant_type": "password", "phone": "13800138000", "code": "123456", "password": "Str0ng!Pass"},
				{"grant_type": "code", "code_type": "sms", "phone": "13800138000", "code": "123456"},
			},
			responseType: reflect.TypeOf(auth.LoginResult{}),
		},
		{
			name:        "login",
			method:      http.MethodPost,
			template:    "/api/v1/auth/login",
			requestType: reflect.TypeOf(LoginReq{}),
			payloads: []map[string]any{
				{"grant_type": "password", "phone": "13800138000", "password": "Str0ng!Pass"},
				{"grant_type": "sms_code", "phone": "13800138000", "code": "123456"},
			},
			responseType: reflect.TypeOf(auth.LoginResult{}),
		},
		{
			name:        "send-code",
			method:      http.MethodPost,
			template:    "/api/v1/auth/send-code",
			requestType: reflect.TypeOf(SendCodeReq{}),
			payloads: []map[string]any{
				{"type": "sms", "target": "13800138000"},
				{"type": "email", "target": "dev@example.com"},
			},
			dataNull: true,
		},
		{
			name:        "reset-password",
			method:      http.MethodPost,
			template:    "/api/v1/auth/reset-password",
			requestType: reflect.TypeOf(ResetPasswordReq{}),
			payloads: []map[string]any{
				{"phone": "13800138000", "code": "123456", "new_password": "Str0ng!Pass"},
				{"email": "dev@example.com", "code": "123456", "new_password": "Str0ng!Pass"},
			},
			responseType: reflect.TypeOf(changePasswordResult{}),
		},
		{
			name:         "refresh",
			method:       http.MethodPost,
			template:     "/api/v1/auth/refresh",
			requestType:  reflect.TypeOf(RefreshReq{}),
			payloads:     []map[string]any{{"refresh_token": "refresh-token"}},
			responseType: reflect.TypeOf(auth.TokenPair{}),
		},
		{
			name:        "logout",
			method:      http.MethodPost,
			template:    "/api/v1/auth/logout",
			requestType: reflect.TypeOf(LogoutReq{}),
			payloads:    []map[string]any{{"refresh_token": "refresh-token"}},
			dataNull:    true,
		},
		{
			name:         "get profile",
			method:       http.MethodGet,
			template:     "/api/v1/user/profile",
			headers:      authHeaders(repo.RoleUser),
			responseType: reflect.TypeOf(userservice.ProfileResult{}),
		},
		{
			name:         "update profile",
			method:       http.MethodPatch,
			template:     "/api/v1/user/profile",
			headers:      authHeaders(repo.RoleUser),
			requestType:  reflect.TypeOf(updateProfileReq{}),
			payloads:     []map[string]any{{"nickname": "tester", "avatar": "https://example.com/a.png"}},
			responseType: reflect.TypeOf(userservice.ProfileResult{}),
		},
		{
			name:         "change password",
			method:       http.MethodPatch,
			template:     "/api/v1/user/password",
			headers:      authHeaders(repo.RoleUser),
			requestType:  reflect.TypeOf(changePasswordReq{}),
			payloads:     []map[string]any{{"old_password": "OldPass123", "new_password": "NewPass123"}},
			responseType: reflect.TypeOf(changePasswordResult{}),
		},
		{
			name:         "list todos",
			method:       http.MethodGet,
			template:     "/api/v1/user/todos",
			query:        "?page=1&page_size=20",
			queryParams:  []string{"page", "page_size"},
			headers:      authHeaders(repo.RoleUser),
			responseType: reflect.TypeOf(pagination.List[todoservice.Item]{}),
		},
		{
			name:         "cursor todos",
			method:       http.MethodGet,
			template:     "/api/v1/user/todos/cursor",
			query:        "?cursor=example&limit=20",
			queryParams:  []string{"cursor", "limit"},
			headers:      authHeaders(repo.RoleUser),
			responseType: reflect.TypeOf(pagination.CursorPage[todoservice.Item]{}),
		},
		{
			name:         "create todo",
			method:       http.MethodPost,
			template:     "/api/v1/user/todos",
			headers:      authHeaders(repo.RoleUser),
			requestType:  reflect.TypeOf(createTodoReq{}),
			payloads:     []map[string]any{{"title": "demo"}},
			responseType: reflect.TypeOf(todoservice.Item{}),
		},
		{
			name:         "get todo",
			method:       http.MethodGet,
			template:     "/api/v1/user/todos/{id}",
			headers:      authHeaders(repo.RoleUser),
			responseType: reflect.TypeOf(todoservice.Item{}),
		},
		{
			name:         "update todo",
			method:       http.MethodPatch,
			template:     "/api/v1/user/todos/{id}",
			headers:      authHeaders(repo.RoleUser),
			requestType:  reflect.TypeOf(updateTodoReq{}),
			payloads:     []map[string]any{{"title": "demo", "done": true}},
			responseType: reflect.TypeOf(todoservice.Item{}),
		},
		{
			name:     "delete todo",
			method:   http.MethodDelete,
			template: "/api/v1/user/todos/{id}",
			headers:  authHeaders(repo.RoleUser),
			dataNull: true,
		},
		{
			name:         "admin ping",
			method:       http.MethodGet,
			template:     "/api/v1/admin/ping",
			headers:      authHeaders(repo.RoleAdmin),
			responseType: reflect.TypeOf(adminPingData{}),
		},
		{
			name:         "admin list users",
			method:       http.MethodGet,
			template:     "/api/v1/admin/users",
			query:        "?page=1&page_size=20&keyword=tester&status=active",
			queryParams:  []string{"page", "page_size", "keyword", "status"},
			headers:      authHeaders(repo.RoleAdmin),
			responseType: reflect.TypeOf(pagination.List[adminservice.UserItem]{}),
		},
		{
			name:         "admin cursor users",
			method:       http.MethodGet,
			template:     "/api/v1/admin/users/cursor",
			query:        "?page_size=20&keyword=tester&status=active&cursor=example",
			queryParams:  []string{"cursor", "page_size", "keyword", "status"},
			headers:      authHeaders(repo.RoleAdmin),
			responseType: reflect.TypeOf(adminservice.CursorPage{}),
		},
		{
			name:         "admin get user",
			method:       http.MethodGet,
			template:     "/api/v1/admin/users/{id}",
			headers:      authHeaders(repo.RoleAdmin),
			responseType: reflect.TypeOf(adminservice.UserItem{}),
		},
		{
			name:         "admin update role",
			method:       http.MethodPatch,
			template:     "/api/v1/admin/users/{id}/role",
			headers:      authHeaders(repo.RoleAdmin),
			requestType:  reflect.TypeOf(updateRoleReq{}),
			payloads:     []map[string]any{{"role": "admin"}},
			responseType: reflect.TypeOf(adminservice.UserItem{}),
		},
		{
			name:         "admin set status",
			method:       http.MethodPatch,
			template:     "/api/v1/admin/users/{id}/status",
			headers:      authHeaders(repo.RoleAdmin),
			requestType:  reflect.TypeOf(setStatusReq{}),
			payloads:     []map[string]any{{"status": "disabled"}},
			responseType: reflect.TypeOf(adminservice.UserItem{}),
		},
	}

	covered := make(map[string]bool, len(cases))
	for _, tc := range cases {
		tc := tc
		covered[tc.method+" "+tc.template] = true
		t.Run(tc.name, func(t *testing.T) {
			runSchemaCase(t, r, doc, tc)
		})
	}

	for _, op := range openapi.OperationsFromDocument(doc) {
		if !covered[op.Key()] {
			t.Errorf("openapi 操作 %s 未被 schema 契约用例覆盖", op.Key())
		}
		delete(covered, op.Key())
	}
	for key := range covered {
		t.Errorf("schema 契约用例引用了文档中不存在的操作 %s", key)
	}
}

// TestOpenAPIDocumentStructure 校验文档自身的结构约束，保证 schema 级校验有完整输入：
// 每个响应都声明 application/json schema 且为 UnifiedResponse 包装，requestBody
// 必须为必填且带 JSON schema，路径占位符都有声明为 required 的 path 参数。
func TestOpenAPIDocumentStructure(t *testing.T) {
	doc, err := openapi.LoadDocument(openapiSpecPath(t))
	if err != nil {
		t.Fatalf("LoadDocument() error = %v", err)
	}

	var unified *openapi3.SchemaRef
	if doc.Components != nil {
		unified = doc.Components.Schemas["UnifiedResponse"]
	}
	if unified == nil || unified.Value == nil {
		t.Fatal("openapi 缺少 components.schemas.UnifiedResponse")
	}
	compareResponseSchema(t, "UnifiedResponse", unified.Value, reflect.TypeOf(resp.Response{}))

	paths := doc.Paths.Map()
	pathKeys := make([]string, 0, len(paths))
	for p := range paths {
		pathKeys = append(pathKeys, p)
	}
	sort.Strings(pathKeys)

	for _, path := range pathKeys {
		item := paths[path]
		if item == nil {
			continue
		}
		placeholders := pathPlaceholders(path)

		ops := item.Operations()
		methods := make([]string, 0, len(ops))
		for m := range ops {
			methods = append(methods, m)
		}
		sort.Strings(methods)

		for _, method := range methods {
			op := ops[method]
			if op == nil {
				continue
			}
			where := strings.ToUpper(method) + " " + path

			if op.Responses == nil || op.Responses.Status(http.StatusOK) == nil {
				t.Errorf("%s: 缺少 200 响应", where)
			} else {
				codes := append([]string(nil), op.Responses.Keys()...)
				sort.Strings(codes)
				for _, code := range codes {
					ref := op.Responses.Value(code)
					if ref == nil || ref.Value == nil {
						t.Errorf("%s: 响应 %s 为空", where, code)
						continue
					}
					media := ref.Value.Content.Get("application/json")
					if media == nil || media.Schema == nil || media.Schema.Value == nil {
						t.Errorf("%s: 响应 %s 缺少 application/json schema", where, code)
						continue
					}
					assertEnvelopeSchema(t, where+" "+code, media.Schema)
				}
			}

			if op.RequestBody != nil {
				if op.RequestBody.Value == nil {
					t.Errorf("%s: requestBody 为空", where)
				} else {
					if !op.RequestBody.Value.Required {
						t.Errorf("%s: requestBody 必须 required: true", where)
					}
					media := op.RequestBody.Value.Content.Get("application/json")
					if media == nil || media.Schema == nil || media.Schema.Value == nil {
						t.Errorf("%s: requestBody 缺少 application/json schema", where)
					}
				}
			}

			checkPathParams(t, where, path, placeholders, item.Parameters, op.Parameters)
		}
	}
}

func runSchemaCase(t *testing.T, r http.Handler, doc *openapi3.T, tc schemaCase) {
	t.Helper()

	item := doc.Paths.Find(tc.template)
	if item == nil {
		t.Fatalf("openapi 缺少路径 %s", tc.template)
	}
	op := item.GetOperation(tc.method)
	if op == nil {
		t.Fatalf("openapi 缺少操作 %s %s", tc.method, tc.template)
	}
	compareOperationQuery(t, tc.name, op, tc)

	var reqSchema *openapi3.Schema
	if tc.requestType != nil {
		if op.RequestBody == nil || op.RequestBody.Value == nil {
			t.Fatalf("映射了 Go 请求类型 %s，但 openapi 未声明 requestBody", tc.requestType)
		}
		media := op.RequestBody.Value.Content.Get("application/json")
		if media == nil || media.Schema == nil || media.Schema.Value == nil {
			t.Fatalf("requestBody 缺少 application/json schema")
		}
		reqSchema = media.Schema.Value
		compareRequestSchema(t, tc.name, reqSchema, tc.requestType)
		if len(tc.payloads) == 0 {
			t.Fatalf("需要至少一个文档认可的代表性请求体")
		}
	} else if op.RequestBody != nil {
		t.Fatalf("openapi 声明了 requestBody，但用例未映射 Go 请求类型")
	}

	dataSchema := responseDataSchema(t, tc.name, op)
	if tc.dataNull {
		if tc.responseType != nil {
			t.Fatalf("同时设置了 dataNull 与 responseType")
		}
		if dataSchema != nil {
			t.Fatalf("预期 data 为 null，但文档声明了具名 data schema")
		}
	} else {
		if tc.responseType == nil {
			t.Fatalf("缺少 responseType 映射")
		}
		if dataSchema == nil {
			t.Fatalf("200 响应缺少具名 data schema")
		}
		compareResponseSchema(t, tc.name, dataSchema, tc.responseType)
	}

	payloads := tc.payloads
	if len(payloads) == 0 {
		payloads = []map[string]any{nil}
	}
	for _, payload := range payloads {
		var reader *bytes.Reader
		if payload != nil {
			if err := reqSchema.VisitJSON(payload); err != nil {
				t.Errorf("文档认可的请求体 %v 不满足 request schema: %v", payload, err)
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			reader = bytes.NewReader(body)
		} else {
			reader = bytes.NewReader(nil)
		}

		target := strings.ReplaceAll(tc.template, "{id}", contractUUID) + tc.query
		req := httptest.NewRequest(tc.method, target, reader)
		req.RemoteAddr = "203.0.113.20:5555"
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for i := 0; i+1 < len(tc.headers); i += 2 {
			req.Header.Set(tc.headers[i], tc.headers[i+1])
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("文档认可请求 payload=%v 被 handler 拒绝: status=%d body=%s", payload, w.Code, w.Body.String())
		}
		var envelope struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("解析响应失败 (%s): %v", w.Body.String(), err)
		}
		if envelope.Code != 0 {
			t.Fatalf("payload=%v 命中请求校验错误: body=%s", payload, w.Body.String())
		}

		assertResponseMatchesSchema(t, op, w.Body.Bytes())
		if tc.dataNull && string(bytes.TrimSpace(envelope.Data)) != "null" {
			t.Errorf("payload=%v 预期 data 为 null，实际=%s", payload, envelope.Data)
		}
	}
}

// responseDataSchema 返回 200 响应中被包裹的具名 data schema；
// 200 只引用 UnifiedResponse（无具名 data 结构）时返回 nil。
func responseDataSchema(t *testing.T, where string, op *openapi3.Operation) *openapi3.Schema {
	t.Helper()

	responseRef := op.Responses.Status(http.StatusOK)
	if responseRef == nil || responseRef.Value == nil {
		t.Fatalf("%s 缺少 200 响应", where)
	}
	media := responseRef.Value.Content.Get("application/json")
	if media == nil || media.Schema == nil || media.Schema.Value == nil {
		t.Fatalf("%s 的 200 响应缺少 application/json schema", where)
	}
	if isUnifiedRef(media.Schema.Ref) {
		return nil
	}
	for _, branch := range media.Schema.Value.AllOf {
		if branch == nil || branch.Value == nil || isUnifiedRef(branch.Ref) {
			continue
		}
		if data := branch.Value.Properties["data"]; data != nil && data.Value != nil {
			return data.Value
		}
	}
	t.Fatalf("%s 的 200 响应既不是 UnifiedResponse，也没有 allOf data schema", where)
	return nil
}

// compareRequestSchema 双向核对 requestBody schema 与 Go 请求 DTO。
func compareRequestSchema(t *testing.T, where string, schema *openapi3.Schema, typ reflect.Type) {
	t.Helper()

	fields := structJSONFields(t, where, typ)
	comparePropertyNames(t, where, schema, fields)

	var wantRequired []string
	for name, f := range fields {
		if bindingHas(f, "required") {
			wantRequired = append(wantRequired, name)
		}
	}
	compareStringSets(t, where+" required", schema.Required, wantRequired)

	for name, f := range fields {
		prop := schema.Properties[name]
		if prop == nil || prop.Value == nil {
			continue // 属性名差异已由 comparePropertyNames 报出
		}
		path := where + "." + name
		checkSchemaType(t, path, prop.Value, f.Type)
		for _, token := range bindingTokens(f) {
			switch {
			case strings.HasPrefix(token, "oneof="):
				allowed := strings.Fields(strings.TrimPrefix(token, "oneof="))
				var docEnum []string
				for _, v := range prop.Value.Enum {
					s, ok := v.(string)
					if !ok {
						t.Errorf("%s: openapi enum 含非字符串值 %v", path, v)
						continue
					}
					docEnum = append(docEnum, s)
				}
				compareStringSets(t, path+" enum(oneof)", docEnum, allowed)
			case strings.HasPrefix(token, "min="):
				if indirectKind(f.Type) == reflect.String && prop.Value.MinLength != parseBindingUint(t, path, token) {
					t.Errorf("%s: binding %s 与 openapi minLength=%d 不一致", path, token, prop.Value.MinLength)
				}
			case strings.HasPrefix(token, "max="):
				if indirectKind(f.Type) == reflect.String {
					n := parseBindingUint(t, path, token)
					if prop.Value.MaxLength == nil || *prop.Value.MaxLength != n {
						t.Errorf("%s: binding %s 与 openapi maxLength=%v 不一致", path, token, maxLengthLabel(prop.Value.MaxLength))
					}
				}
			case strings.HasPrefix(token, "len="):
				if indirectKind(f.Type) == reflect.String {
					n := parseBindingUint(t, path, token)
					if prop.Value.MinLength != n || prop.Value.MaxLength == nil || *prop.Value.MaxLength != n {
						t.Errorf("%s: binding %s 与 openapi minLength=%d maxLength=%v 不一致",
							path, token, prop.Value.MinLength, maxLengthLabel(prop.Value.MaxLength))
					}
				}
			}
		}
	}
}

// compareResponseSchema 双向核对响应 data schema 与 Go 响应类型（递归处理嵌套对象与数组）。
func compareResponseSchema(t *testing.T, where string, schema *openapi3.Schema, typ reflect.Type) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	checkSchemaType(t, where, schema, typ)
	switch typ.Kind() {
	case reflect.Struct:
		fields := structJSONFields(t, where, typ)
		comparePropertyNames(t, where, schema, fields)

		var wantRequired []string
		for name, f := range fields {
			if !jsonFieldOptional(f) {
				wantRequired = append(wantRequired, name)
			}
		}
		compareStringSets(t, where+" required", schema.Required, wantRequired)

		for name, f := range fields {
			prop := schema.Properties[name]
			if prop == nil || prop.Value == nil {
				continue // 属性名差异已由 comparePropertyNames 报出
			}
			compareResponseSchema(t, where+"."+name, prop.Value, f.Type)
		}
	case reflect.Slice, reflect.Array:
		if schema.Items == nil || schema.Items.Value == nil {
			t.Errorf("%s: openapi array 缺少 items schema", where)
			return
		}
		compareResponseSchema(t, where+"[]", schema.Items.Value, typ.Elem())
	}
}

func checkSchemaType(t *testing.T, where string, schema *openapi3.Schema, typ reflect.Type) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	var want string
	switch typ.Kind() {
	case reflect.String:
		want = "string"
	case reflect.Bool:
		want = "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		want = "integer"
	case reflect.Float32, reflect.Float64:
		want = "number"
	case reflect.Slice, reflect.Array:
		want = "array"
	case reflect.Struct:
		want = "object"
	case reflect.Interface:
		return // 任意类型（如 UnifiedResponse.data）
	default:
		t.Errorf("%s: 未支持的 Go 类型 %s", where, typ)
		return
	}

	var got []string
	if schema.Type != nil {
		got = schema.Type.Slice()
	}
	if !schema.Type.Is(want) {
		t.Errorf("%s: openapi type=%v，Go 类型 %s 要求 %q", where, got, typ, want)
	}
}

func structJSONFields(t *testing.T, where string, typ reflect.Type) map[string]reflect.StructField {
	t.Helper()

	fields := make(map[string]reflect.StructField, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Anonymous {
			// 匿名嵌入会让 JSON 字段来自多个结构体，本测试按扁平字段核对；
			// 静默跳过会造成漏检，因此遇到即失败，要求显式字段或改用具名嵌套。
			t.Fatalf("%s: %s 含匿名嵌入字段 %s，契约测试不支持", where, typ, f.Name)
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		fields[name] = f
	}
	return fields
}

func comparePropertyNames(t *testing.T, where string, schema *openapi3.Schema, fields map[string]reflect.StructField) {
	t.Helper()

	docNames := sortedKeys(schema.Properties)
	goNames := make([]string, 0, len(fields))
	for name := range fields {
		goNames = append(goNames, name)
	}
	sort.Strings(goNames)

	if strings.Join(docNames, ",") != strings.Join(goNames, ",") {
		t.Errorf("openapi 属性名与 Go json tag 不一致 (%s):\n  openapi: %v\n  go:      %v",
			where, docNames, goNames)
	}
}

func compareStringSets(t *testing.T, where string, doc, want []string) {
	t.Helper()

	a := append([]string(nil), doc...)
	b := append([]string(nil), want...)
	sort.Strings(a)
	sort.Strings(b)
	if strings.Join(a, ",") != strings.Join(b, ",") {
		t.Errorf("%s 不一致: openapi=%v go=%v", where, a, b)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func jsonFieldOptional(f reflect.StructField) bool {
	_, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
	return slices.Contains(strings.Split(opts, ","), "omitempty")
}

func bindingTokens(f reflect.StructField) []string {
	tag := f.Tag.Get("binding")
	if tag == "" {
		return nil
	}
	return strings.Split(tag, ",")
}

func bindingHas(f reflect.StructField, keyword string) bool {
	return slices.Contains(bindingTokens(f), keyword)
}

func indirectKind(typ reflect.Type) reflect.Kind {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ.Kind()
}

func parseBindingUint(t *testing.T, where, token string) uint64 {
	t.Helper()
	_, raw, _ := strings.Cut(token, "=")
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		t.Fatalf("%s: 无法解析 binding 约束 %q: %v", where, token, err)
	}
	return n
}

func maxLengthLabel(p *uint64) any {
	if p == nil {
		return "未设置"
	}
	return *p
}

func isUnifiedRef(ref string) bool {
	return strings.HasSuffix(ref, "/UnifiedResponse")
}

func assertEnvelopeSchema(t *testing.T, where string, ref *openapi3.SchemaRef) {
	t.Helper()
	if isUnifiedRef(ref.Ref) {
		return
	}
	if ref.Value != nil {
		for _, branch := range ref.Value.AllOf {
			if branch != nil && isUnifiedRef(branch.Ref) {
				return
			}
		}
	}
	t.Errorf("%s: schema 不是 UnifiedResponse 包装（$ref 或 allOf）", where)
}

var pathPlaceholderPattern = regexp.MustCompile(`\{([^{}]+)\}`)

func pathPlaceholders(path string) []string {
	matches := pathPlaceholderPattern.FindAllStringSubmatch(path, -1)
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, m[1])
	}
	return names
}

func checkPathParams(t *testing.T, where, path string, placeholders []string, params ...openapi3.Parameters) {
	t.Helper()

	declared := make(map[string]*openapi3.Parameter)
	for _, list := range params {
		for _, ref := range list {
			if ref == nil || ref.Value == nil || ref.Value.In != openapi3.ParameterInPath {
				continue
			}
			declared[ref.Value.Name] = ref.Value
		}
	}

	for _, name := range placeholders {
		p := declared[name]
		switch {
		case p == nil:
			t.Errorf("%s: 路径占位符 {%s} 未声明 path 参数", where, name)
		case !p.Required:
			t.Errorf("%s: path 参数 %s 必须 required: true", where, name)
		case p.Schema == nil || p.Schema.Value == nil || !p.Schema.Value.Type.Is("string"):
			t.Errorf("%s: path 参数 %s 缺少 string schema", where, name)
		}
	}
	for name := range declared {
		if !slices.Contains(placeholders, name) {
			t.Errorf("%s: 声明的 path 参数 %s 不在路径模板 %s 中", where, name, path)
		}
	}
}

// assertResponseMatchesSchema 用文档里的 200 schema 校验真实响应体。
func assertResponseMatchesSchema(t *testing.T, op *openapi3.Operation, body []byte) {
	t.Helper()

	respRef := op.Responses.Status(http.StatusOK)
	if respRef == nil || respRef.Value == nil {
		t.Fatalf("openapi is missing 200 response for operation %q", op.OperationID)
	}
	media := respRef.Value.Content.Get("application/json")
	if media == nil || media.Schema == nil || media.Schema.Value == nil {
		t.Fatalf("openapi is missing the 200 application/json schema for operation %q", op.OperationID)
	}

	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if err := media.Schema.Value.VisitJSON(decoded); err != nil {
		t.Errorf("response does not match documented schema: %v\nbody: %s", err, body)
	}
}

// compareOperationQuery 保证三处一致：文档声明的查询参数、用例声明的参数名、
// 样例 query 串实际使用的参数名；文档增删参数或样例用了未声明参数都会失败。
func compareOperationQuery(t *testing.T, where string, op *openapi3.Operation, tc schemaCase) {
	t.Helper()

	declared := make([]string, 0, len(op.Parameters))
	for _, ref := range op.Parameters {
		if ref == nil || ref.Value == nil || ref.Value.In != openapi3.ParameterInQuery {
			continue
		}
		declared = append(declared, ref.Value.Name)
	}
	compareStringSets(t, where+" query 参数（文档 vs 用例声明）", declared, tc.queryParams)

	if tc.query == "" {
		return
	}
	values, err := url.ParseQuery(strings.TrimPrefix(tc.query, "?"))
	if err != nil {
		t.Fatalf("%s: 解析样例 query %q: %v", where, tc.query, err)
	}
	compareStringSets(t, where+" query 参数（用例声明 vs 样例串）", tc.queryParams, sortedKeys(values))
}

// queryParamSpec 是对文档查询参数的期望；nil 字段表示文档不应声明该约束。
type queryParamSpec struct {
	name string
	typ  string
	enum []string
	min  *float64
	max  *float64
	def  *float64
}

// pageQuerySpecs 供页码列表与生成模块共用，不依赖示例模块是否保留。
func pageQuerySpecs() []queryParamSpec {
	num := func(v float64) *float64 { return &v }
	return []queryParamSpec{
		{name: "page", typ: "integer", min: num(1), max: num(float64(pagination.MaxPage)), def: num(float64(pagination.DefaultPage))},
		{name: "page_size", typ: "integer", min: num(1), max: num(float64(pagination.MaxPageSize)), def: num(float64(pagination.DefaultPageSize))},
	}
}

// 后台沿用 page_size，用户模块使用 limit，二者共用游标和条数约束。
func cursorQuerySpecs(sizeParam string) []queryParamSpec {
	num := func(v float64) *float64 { return &v }
	return []queryParamSpec{
		{name: "cursor", typ: "string"},
		{name: sizeParam, typ: "integer", min: num(1), max: num(float64(pagination.MaxPageSize)), def: num(float64(pagination.DefaultPageSize))},
	}
}

// TestOpenAPIQueryParamConstraints 把列表接口的查询参数约束钉到代码常量：
// page/page_size/limit 的 minimum/maximum/default 必须与 pkg/pagination 常量一致，
// status 的 enum 必须与 repo 的状态常量一致；改常量而漏改文档会失败。
func TestOpenAPIQueryParamConstraints(t *testing.T) {
	doc, err := openapi.LoadDocument(openapiSpecPath(t))
	if err != nil {
		t.Fatalf("LoadDocument() error = %v", err)
	}

	cases := []struct {
		key    string
		params []queryParamSpec
	}{
		// scaffold:query-cases
		{
			key:    "GET /api/v1/user/todos/cursor",
			params: cursorQuerySpecs("limit"),
		},
		{
			key:    "GET /api/v1/user/todos",
			params: pageQuerySpecs(),
		},
		{
			key: "GET /api/v1/admin/users/cursor",
			params: append(cursorQuerySpecs("page_size"),
				queryParamSpec{name: "keyword", typ: "string"},
				queryParamSpec{name: "status", typ: "string", enum: []string{repo.StatusActive, repo.StatusDisabled}},
			),
		},
		{
			key: "GET /api/v1/admin/users",
			params: append(pageQuerySpecs(),
				queryParamSpec{name: "keyword", typ: "string"},
				queryParamSpec{name: "status", typ: "string", enum: []string{repo.StatusActive, repo.StatusDisabled}},
			),
		},
	}

	for _, tc := range cases {
		method, path, ok := strings.Cut(tc.key, " ")
		if !ok {
			t.Fatalf("用例 key %q 不是 'METHOD PATH' 形式", tc.key)
		}
		item := doc.Paths.Find(path)
		if item == nil {
			t.Fatalf("openapi 缺少路径 %s", path)
		}
		op := item.GetOperation(method)
		if op == nil {
			t.Fatalf("openapi 缺少操作 %s", tc.key)
		}

		declared := make(map[string]*openapi3.Parameter)
		for _, ref := range op.Parameters {
			if ref == nil || ref.Value == nil || ref.Value.In != openapi3.ParameterInQuery {
				continue
			}
			declared[ref.Value.Name] = ref.Value
		}
		names := make([]string, 0, len(tc.params))
		for _, spec := range tc.params {
			names = append(names, spec.name)
		}
		compareStringSets(t, tc.key+" query 参数", sortedKeys(declared), names)

		for _, spec := range tc.params {
			param := declared[spec.name]
			if param == nil {
				t.Errorf("%s: 文档缺少查询参数 %s", tc.key, spec.name)
				continue
			}
			if param.Required {
				t.Errorf("%s.%s: 查询参数不应声明 required", tc.key, spec.name)
			}
			if param.Schema == nil || param.Schema.Value == nil {
				t.Errorf("%s.%s: 查询参数缺少 schema", tc.key, spec.name)
				continue
			}
			schema := param.Schema.Value
			if !schema.Type.Is(spec.typ) {
				t.Errorf("%s.%s: 文档 type=%v，期望 %q", tc.key, spec.name, schema.Type.Slice(), spec.typ)
			}
			compareFloatConstraint(t, tc.key+"."+spec.name, "minimum", schema.Min, spec.min)
			compareFloatConstraint(t, tc.key+"."+spec.name, "maximum", schema.Max, spec.max)
			if spec.enum == nil {
				if len(schema.Enum) > 0 {
					t.Errorf("%s.%s: 文档声明了 enum=%v，用例期望无枚举", tc.key, spec.name, schema.Enum)
				}
			} else {
				compareStringSets(t, tc.key+"."+spec.name+" enum", enumStrings(t, tc.key+"."+spec.name, schema), spec.enum)
			}
			if spec.def == nil {
				if schema.Default != nil {
					t.Errorf("%s.%s: 文档声明了 default=%v，用例期望未声明", tc.key, spec.name, schema.Default)
				}
			} else if got, ok := numericValue(schema.Default); !ok || got != *spec.def {
				t.Errorf("%s.%s: 文档 default=%v，期望 %v", tc.key, spec.name, schema.Default, *spec.def)
			}
		}
	}
}

// TestOpenAPIQueryParamBehavior 断言文档声明的 page/page_size 上下界与真实解析一致：
// 小于 1 回落默认值，超过上限被钳制（pagination.ParseQuery 的实现契约）。
func TestOpenAPIQueryParamBehavior(t *testing.T) {
	r, ts := newTestServer(t)
	ts.todo.listFn = func(_ context.Context, _ string, q pagination.Query) (pagination.List[todoservice.Item], error) {
		return pagination.NewList([]todoservice.Item{}, q, 0), nil
	}
	ts.admin.listFn = func(_ context.Context, _ adminservice.ListInput, q pagination.Query) (pagination.List[adminservice.UserItem], error) {
		return pagination.NewList([]adminservice.UserItem{}, q, 0), nil
	}

	cases := []struct {
		name                   string
		target                 string
		headers                []string
		wantPage, wantPageSize int
	}{
		{"page 小于下界回落默认", "/api/v1/user/todos?page=0&page_size=1000", authHeaders(repo.RoleUser), pagination.DefaultPage, pagination.MaxPageSize},
		{"page 超过上限被钳制", "/api/v1/user/todos?page=10001", authHeaders(repo.RoleUser), pagination.MaxPage, pagination.DefaultPageSize},
		{"admin 列表复用同一钳制", "/api/v1/admin/users?page=10001&page_size=1000", authHeaders(repo.RoleAdmin), pagination.MaxPage, pagination.MaxPageSize},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, body := doJSON(t, r, http.MethodGet, tc.target, nil, tc.headers...)
			assertStatusCode(t, w, body, http.StatusOK, 0)

			var data struct {
				Page     int `json:"page"`
				PageSize int `json:"page_size"`
			}
			if err := json.Unmarshal(body.Data, &data); err != nil {
				t.Fatalf("解析分页响应失败 (%s): %v", body.Data, err)
			}
			if data.Page != tc.wantPage || data.PageSize != tc.wantPageSize {
				t.Errorf("page/page_size = %d/%d，期望 %d/%d", data.Page, data.PageSize, tc.wantPage, tc.wantPageSize)
			}
		})
	}
}

// TestOpenAPIResponseEnums 把响应体中的枚举钉在代码常量上：文档删除/新增/改错
// 枚举值（如漏掉 disabled）都会失败；新增枚举必须显式登记，避免静默漂移。
func TestOpenAPIResponseEnums(t *testing.T) {
	doc, err := openapi.LoadDocument(openapiSpecPath(t))
	if err != nil {
		t.Fatalf("LoadDocument() error = %v", err)
	}

	want := map[string][]string{
		"UserInfo.role":       {repo.RoleAdmin, repo.RoleUser},
		"UserProfile.role":    {repo.RoleAdmin, repo.RoleUser},
		"AdminUser.role":      {repo.RoleAdmin, repo.RoleUser},
		"AdminUser.status":    {repo.StatusActive, repo.StatusDisabled},
		"ReadyData.status":    {"ready", "unready"},
		"AdminPingData.scope": {repo.RoleAdmin},
	}

	got := make(map[string][]string)
	for _, name := range []string{"UserInfo", "UserProfile", "AdminUser", "ReadyData", "AdminPingData"} {
		ref := doc.Components.Schemas[name]
		if ref == nil || ref.Value == nil {
			t.Fatalf("openapi 缺少 components.schemas.%s", name)
		}
		collectSchemaEnums(t, name, ref.Value, got)
	}

	for key, vals := range want {
		compareStringSets(t, "response enum "+key, got[key], vals)
	}
	for key, vals := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("文档新增响应枚举 %s=%v，请在用例中显式登记", key, vals)
		}
	}
}

func collectSchemaEnums(t *testing.T, prefix string, schema *openapi3.Schema, out map[string][]string) {
	t.Helper()

	if schema == nil {
		return
	}
	if len(schema.Enum) > 0 {
		out[prefix] = enumStrings(t, prefix, schema)
	}
	for name, prop := range schema.Properties {
		if prop == nil || prop.Value == nil {
			continue
		}
		collectSchemaEnums(t, prefix+"."+name, prop.Value, out)
	}
	if schema.Items != nil && schema.Items.Value != nil {
		collectSchemaEnums(t, prefix+"[]", schema.Items.Value, out)
	}
}

func enumStrings(t *testing.T, where string, schema *openapi3.Schema) []string {
	t.Helper()

	out := make([]string, 0, len(schema.Enum))
	for _, v := range schema.Enum {
		s, ok := v.(string)
		if !ok {
			t.Errorf("%s: enum 含非字符串值 %v", where, v)
			continue
		}
		out = append(out, s)
	}
	return out
}

func compareFloatConstraint(t *testing.T, where, field string, got, want *float64) {
	t.Helper()

	switch {
	case want == nil && got != nil:
		t.Errorf("%s: 文档声明了 %s=%v，用例期望未声明", where, field, *got)
	case want != nil && got == nil:
		t.Errorf("%s: 文档缺少 %s，期望 %v", where, field, *want)
	case want != nil && got != nil && *got != *want:
		t.Errorf("%s: 文档 %s=%v，期望 %v", where, field, *got, *want)
	}
}

func numericValue(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}
