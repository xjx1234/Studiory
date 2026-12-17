package http

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"backend/internal/repo"
	todoservice "backend/internal/service/todo"
	userservice "backend/internal/service/user"
	"backend/pkg/errcode"
)

const patchTodoPath = "/api/v1/user/todos/11111111-1111-4111-8111-111111111111"

// TestUpdateTodo_TitleOnly 是 PATCH 语义回归：只传 title 时，
// service 收到的 Done 必须是 nil（未提供），不能是 bool 零值 false。
func TestUpdateTodo_TitleOnly(t *testing.T) {
	r, ts := newTestServer(t)
	var got *todoservice.UpdateInput
	ts.todo.updateFn = func(_ context.Context, _, todoID string, in *todoservice.UpdateInput) (*todoservice.Item, error) {
		got = in
		return &todoservice.Item{ID: todoID, Title: "renamed", Done: true}, nil
	}

	w, body := doJSON(t, r, http.MethodPatch, patchTodoPath, map[string]any{"title": "renamed"}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)

	if got == nil || got.Title == nil || *got.Title != "renamed" {
		t.Fatalf("title 未按请求传入: %+v", got)
	}
	if got.Done != nil {
		t.Fatalf("done 未提供却被传成 %v（会把原本 true 的 done 静默重置）", *got.Done)
	}
}

// TestUpdateTodo_DoneFalseOnly 验证显式 done=false 与「未提供」可区分。
func TestUpdateTodo_DoneFalseOnly(t *testing.T) {
	r, ts := newTestServer(t)
	var got *todoservice.UpdateInput
	ts.todo.updateFn = func(_ context.Context, _, _ string, in *todoservice.UpdateInput) (*todoservice.Item, error) {
		got = in
		return &todoservice.Item{ID: "todo-1", Title: "kept"}, nil
	}

	w, body := doJSON(t, r, http.MethodPatch, patchTodoPath, map[string]any{"done": false}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)

	if got == nil || got.Done == nil || *got.Done {
		t.Fatalf("done=false 未被识别为显式取值: %+v", got)
	}
	if got.Title != nil {
		t.Fatalf("title 未提供却被传成 %q", *got.Title)
	}
}

// TestUpdateTodo_EmptyBodyRejected 验证没有任何字段的 PATCH 返回参数校验错误，
// 而不是成功返回却什么都没改。（profile 的同名场景见 router_test.go 的
// TestUpdateProfile_EmptyBody。）
func TestUpdateTodo_EmptyBodyRejected(t *testing.T) {
	r, _ := newTestServer(t)

	w, body := doJSON(t, r, http.MethodPatch, patchTodoPath, map[string]any{}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

// TestUpdateTodo_EmptyTitleRejected 验证显式传空串被 min=1 拦截：空标题必须
// 返回 400，不能被当成「未提供」静默忽略。
func TestUpdateTodo_EmptyTitleRejected(t *testing.T) {
	r, ts := newTestServer(t)
	called := false
	ts.todo.updateFn = func(_ context.Context, _, todoID string, _ *todoservice.UpdateInput) (*todoservice.Item, error) {
		called = true
		return &todoservice.Item{ID: todoID}, nil
	}

	w, body := doJSON(t, r, http.MethodPatch, patchTodoPath, map[string]any{"title": ""}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
	if called {
		t.Error("空标题应被请求绑定拦截，不能进入 service")
	}
}

// TestUpdateTodo_SnakeCaseResponse 钉住对外 JSON 命名：时间戳字段统一 snake_case。
func TestUpdateTodo_SnakeCaseResponse(t *testing.T) {
	r, ts := newTestServer(t)
	ts.todo.updateFn = func(_ context.Context, _, todoID string, _ *todoservice.UpdateInput) (*todoservice.Item, error) {
		return &todoservice.Item{
			ID:        todoID,
			Title:     "demo",
			CreatedAt: "2026-06-05T10:00:00Z",
			UpdatedAt: "2026-06-05T10:00:00Z",
		}, nil
	}

	w, body := doJSON(t, r, http.MethodPatch, patchTodoPath, map[string]any{"done": true}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)

	var data map[string]any
	if err := json.Unmarshal(body.Data, &data); err != nil {
		t.Fatalf("decode data: %v", err)
	}
	for _, key := range []string{"created_at", "updated_at"} {
		if _, ok := data[key]; !ok {
			t.Errorf("响应缺少 snake_case 字段 %q: %v", key, data)
		}
	}
	for _, key := range []string{"createdAt", "updatedAt"} {
		if _, ok := data[key]; ok {
			t.Errorf("响应仍包含 camelCase 字段 %q: %v", key, data)
		}
	}
}

// TestUpdateProfile_ExplicitEmptyAvatar 验证显式空串能清空 avatar。
func TestUpdateProfile_ExplicitEmptyAvatar(t *testing.T) {
	r, ts := newTestServer(t)
	var got *userservice.UpdateProfileInput
	ts.user.updateProfileFn = func(_ context.Context, userID string, in *userservice.UpdateProfileInput) (*userservice.ProfileResult, error) {
		got = in
		return defaultProfile(userID), nil
	}

	w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/profile", map[string]any{"avatar": ""}, authHeaders(repo.RoleUser)...)
	assertStatusCode(t, w, body, http.StatusOK, 0)

	if got == nil || got.Avatar == nil || *got.Avatar != "" {
		t.Fatalf("avatar 显式空串未透传: %+v", got)
	}
	if got.Nickname != nil {
		t.Fatalf("nickname 未提供却被传成 %q", *got.Nickname)
	}
}

// TestUpdateProfile_AvatarURLValidation 校验 PATCH /api/v1/user/profile 的 avatar scheme：
// 允许绝对 https URL 与显式空串；拒绝 http/javascript/data/相对路径/缺主机名。
func TestUpdateProfile_AvatarURLValidation(t *testing.T) {
	t.Run("accepts valid https url", func(t *testing.T) {
		r, ts := newTestServer(t)
		var got *userservice.UpdateProfileInput
		ts.user.updateProfileFn = func(_ context.Context, userID string, in *userservice.UpdateProfileInput) (*userservice.ProfileResult, error) {
			got = in
			p := defaultProfile(userID)
			p.Avatar = *in.Avatar
			return p, nil
		}

		w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/profile",
			map[string]any{"avatar": "https://cdn.example.com/a.png"}, authHeaders(repo.RoleUser)...)
		assertStatusCode(t, w, body, http.StatusOK, 0)
		if got == nil || got.Avatar == nil || *got.Avatar != "https://cdn.example.com/a.png" {
			t.Fatalf("unexpected avatar input: %+v", got)
		}
	})

	for _, bad := range []string{
		"http://example.com/a.png",
		"javascript:alert(1)",
		"data:image/png;base64,AAA=",
		"/avatars/a.png",
		"https:///a.png",
	} {
		t.Run("rejects "+bad, func(t *testing.T) {
			r, ts := newTestServer(t)
			called := false
			ts.user.updateProfileFn = func(_ context.Context, userID string, _ *userservice.UpdateProfileInput) (*userservice.ProfileResult, error) {
				called = true
				return defaultProfile(userID), nil
			}

			w, body := doJSON(t, r, http.MethodPatch, "/api/v1/user/profile",
				map[string]any{"avatar": bad}, authHeaders(repo.RoleUser)...)
			assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
			if called {
				t.Fatalf("invalid avatar %q reached service layer", bad)
			}
		})
	}
}
