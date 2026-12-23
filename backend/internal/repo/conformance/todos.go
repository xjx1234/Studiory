//go:build integration

package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

func mustCreateTodo(t *testing.T, env Env, userID uuid.UUID, title string) *repo.Todo {
	t.Helper()
	todo, err := env.Storage.Todos().Create(context.Background(), userID, title)
	if err != nil {
		t.Fatalf("create todo %q: %v", title, err)
	}
	return todo
}

func mustGetTodo(t *testing.T, env Env, id, userID uuid.UUID) *repo.Todo {
	t.Helper()
	todo, err := env.Storage.Todos().GetByIDAndUserID(context.Background(), id, userID)
	if err != nil {
		t.Fatalf("get todo %v: %v", id, err)
	}
	return todo
}

// testTodoCreateAndGet 固定 Create 的返回契约：新行立即可读、done 默认 false、
// 时间戳由库填充（Create 没有调用方时间戳参数），随机 ID 查询映射 ErrNotFound。
func testTodoCreateAndGet(t *testing.T, env Env) {
	ctx := context.Background()
	u := createUser(t, env, repo.RoleUser)
	start := time.Now()

	created := mustCreateTodo(t, env, u.ID, "first todo")
	if created.ID == uuid.Nil {
		t.Fatal("expected non-nil todo ID")
	}
	if created.UserID != u.ID || created.Title != "first todo" || created.Done {
		t.Errorf("created todo mismatch: %+v", created)
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Errorf("created timestamps not filled by DB: %+v", created)
	}
	// 弱 oracle：Create 没有调用方时间戳参数，无法像 Audit 那样用哨兵证明
	// 「忽略入参」；Go 侧 time.Now() 与库默认在外部行为上不可区分。这里只锁
	// 时间戳非零且贴近当前时间。
	if created.CreatedAt.Before(start.Add(-time.Minute)) || created.CreatedAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("created_at = %v, want within one minute of %v", created.CreatedAt, start)
	}

	got := mustGetTodo(t, env, created.ID, u.ID)
	if got.ID != created.ID || got.UserID != u.ID || got.Title != created.Title ||
		got.Done != created.Done || !got.CreatedAt.Equal(created.CreatedAt) || !got.UpdatedAt.Equal(created.UpdatedAt) {
		t.Errorf("GetByIDAndUserID = %+v, want %+v", got, created)
	}

	if _, err := env.Storage.Todos().GetByIDAndUserID(ctx, uuid.New(), u.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Get(random) error = %v, want ErrNotFound", err)
	}
}

// testTodoUpdate 固定 PATCH 语义：只写非 nil 字段（另一字段保持原值），
// updated_at 前进而 created_at 不变；目标行不存在（随机 ID 或错误的 user_id）
// 一律映射 ErrNotFound。
func testTodoUpdate(t *testing.T, env Env) {
	ctx := context.Background()
	u := createUser(t, env, repo.RoleUser)
	todos := env.Storage.Todos()

	created := mustCreateTodo(t, env, u.ID, "before")
	// 严格 After 依赖两点：两引擎时间戳都是微秒精度，且 Create/Update 是独立
	// 语句（PG now() 取事务开始时间——若两者被并入同一事务，updated_at 不会
	// 前进，断言会响亮失败而非静默漂移）。2ms 间隔用来消掉微秒并列。
	time.Sleep(2 * time.Millisecond)

	// 只更新 done：title 必须保持原值（修复前会被空串覆盖）。
	done := true
	updated, err := todos.Update(ctx, created.ID, u.ID, nil, &done)
	if err != nil {
		t.Fatalf("Update(done only): %v", err)
	}
	if updated.Title != "before" || !updated.Done {
		t.Errorf("done-only update overwrote title: %+v", updated)
	}
	if !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Errorf("created_at changed on update: %v -> %v", created.CreatedAt, updated.CreatedAt)
	}
	if !updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("updated_at did not advance: %v -> %v", created.UpdatedAt, updated.UpdatedAt)
	}

	// 只更新 title：done 必须保持 true（修复前会被静默重置为 false）。
	title := "after"
	updated, err = todos.Update(ctx, created.ID, u.ID, &title, nil)
	if err != nil {
		t.Fatalf("Update(title only): %v", err)
	}
	if updated.Title != "after" || !updated.Done {
		t.Errorf("title-only update reset done: %+v", updated)
	}

	// 两个字段都覆盖：显式 false 必须生效。
	no := false
	updated, err = todos.Update(ctx, created.ID, u.ID, &title, &no)
	if err != nil {
		t.Fatalf("Update(both): %v", err)
	}
	if updated.Done {
		t.Errorf("explicit done=false was ignored: %+v", updated)
	}

	got := mustGetTodo(t, env, created.ID, u.ID)
	if got.Title != "after" || got.Done {
		t.Errorf("Get after Update = %+v", got)
	}

	if _, err := todos.Update(ctx, uuid.New(), u.ID, &title, &done); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Update(random) error = %v, want ErrNotFound", err)
	}
}

// testTodoDelete 固定删除语义：删除后不可见，重复删除与随机 ID 删除都映射 ErrNotFound。
func testTodoDelete(t *testing.T, env Env) {
	ctx := context.Background()
	u := createUser(t, env, repo.RoleUser)
	todos := env.Storage.Todos()

	created := mustCreateTodo(t, env, u.ID, "to delete")
	if err := todos.Delete(ctx, created.ID, u.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := todos.GetByIDAndUserID(ctx, created.ID, u.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Get after Delete error = %v, want ErrNotFound", err)
	}
	if n, err := todos.CountByUserID(ctx, u.ID); err != nil || n != 0 {
		t.Errorf("Count after Delete = %d, err = %v; want 0", n, err)
	}
	list, err := todos.ListByUserIDPaginated(ctx, u.ID, 10, 0)
	if err != nil {
		t.Fatalf("List after Delete: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("List after Delete len = %d, want 0", len(list))
	}
	if err := todos.Delete(ctx, created.ID, u.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("second Delete error = %v, want ErrNotFound", err)
	}
	if err := todos.Delete(ctx, uuid.New(), u.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Delete(random) error = %v, want ErrNotFound", err)
	}
}

// testTodoCrossUserIsolation 固定租户边界：Get/Update/Delete 都带 user_id 条件，
// 拿他人 todo ID 操作一律 ErrNotFound，且不得改动原行。
func testTodoCrossUserIsolation(t *testing.T, env Env) {
	ctx := context.Background()
	owner := createUser(t, env, repo.RoleUser)
	other := createUser(t, env, repo.RoleUser)
	todos := env.Storage.Todos()

	owned := mustCreateTodo(t, env, owner.ID, "owner todo")
	otherTodo := mustCreateTodo(t, env, other.ID, "other todo")

	list, err := todos.ListByUserIDPaginated(ctx, owner.ID, 10, 0)
	if err != nil {
		t.Fatalf("List(owner): %v", err)
	}
	if len(list) != 1 || list[0].ID != owned.ID {
		t.Errorf("List(owner) = %+v, want only %v", list, owned.ID)
	}
	if n, err := todos.CountByUserID(ctx, owner.ID); err != nil || n != 1 {
		t.Errorf("Count(owner) = %d, err = %v; want 1", n, err)
	}
	if n, err := todos.CountByUserID(ctx, other.ID); err != nil || n != 1 {
		t.Errorf("Count(other) = %d, err = %v; want 1", n, err)
	}

	if _, err := todos.GetByIDAndUserID(ctx, owned.ID, other.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Get(owner todo as other) error = %v, want ErrNotFound", err)
	}
	yes := true
	if _, err := todos.Update(ctx, owned.ID, other.ID, nil, &yes); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Update(owner todo as other) error = %v, want ErrNotFound", err)
	}
	if err := todos.Delete(ctx, owned.ID, other.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Delete(owner todo as other) error = %v, want ErrNotFound", err)
	}
	kept := mustGetTodo(t, env, owned.ID, owner.ID)
	if kept.Title != "owner todo" || kept.Done {
		t.Errorf("todo modified by cross-user update: %+v", kept)
	}

	if err := todos.Delete(ctx, otherTodo.ID, owner.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Delete(other todo as owner) error = %v, want ErrNotFound", err)
	}
	if got := mustGetTodo(t, env, otherTodo.ID, other.ID); got.ID != otherTodo.ID {
		t.Errorf("other's todo missing after cross-user delete: %+v", got)
	}
}

// testTodoPaginationOrder 验证并列的创建时间横跨页边界时仍按 ID 倒序，不重不漏。
func testTodoPaginationOrder(t *testing.T, env Env) {
	ctx := context.Background()
	u := createUser(t, env, repo.RoleUser)
	todos := env.Storage.Todos()

	const total = 4
	ids := make([]uuid.UUID, 0, total)
	for i := 0; i < total; i++ {
		todo := mustCreateTodo(t, env, u.ID, fmt.Sprintf("page-%d", i))
		ids = append(ids, todo.ID)
	}
	// page-0 较新，其余三行同刻，跨越第 1、2 页。
	if _, err := env.DB.ExecContext(ctx, `UPDATE todos SET created_at = '2020-01-01 00:00:00' WHERE title <> 'page-0'`); err != nil {
		t.Fatal(err)
	}

	if n, err := todos.CountByUserID(ctx, u.ID); err != nil || n != total {
		t.Fatalf("Count = %d, err = %v; want %d", n, err, total)
	}

	page1, err := todos.ListByUserIDPaginated(ctx, u.ID, 3, 0)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	page2, err := todos.ListByUserIDPaginated(ctx, u.ID, 3, 3)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page1) != 3 || len(page2) != 1 {
		t.Fatalf("page sizes = %d/%d, want 3/1", len(page1), len(page2))
	}

	sortIDsDesc(ids[1:])
	want := ids
	got := []uuid.UUID{page1[0].ID, page1[1].ID, page1[2].ID, page2[0].ID}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pagination order = %v, want %v (created_at DESC, id DESC)", got, want)
		}
	}

	empty, err := todos.ListByUserIDPaginated(ctx, u.ID, 3, total)
	if err != nil {
		t.Fatalf("page past end: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("page past end len = %d, want 0", len(empty))
	}

	// 跨用户记录不能占用分页名额。删掉游标行并写入新记录后，应继续读取同刻的较小 ID。
	other := createUser(t, env, repo.RoleUser)
	mustCreateTodo(t, env, other.ID, "other")
	first, err := todos.ListByUserIDCursor(ctx, u.ID, nil, 3)
	if err != nil || len(first) != 3 || first[0].ID != ids[0] || first[1].ID != ids[1] || first[2].ID != ids[2] {
		t.Fatalf("first cursor page: %+v err=%v", first, err)
	}
	after := &repo.ListPosition{ID: first[2].ID, CreatedAt: first[2].CreatedAt}
	if err := todos.Delete(ctx, after.ID, u.ID); err != nil {
		t.Fatal(err)
	}
	mustCreateTodo(t, env, u.ID, "newer")
	last, err := todos.ListByUserIDCursor(ctx, u.ID, after, 3)
	if err != nil || len(last) != 1 || last[0].ID != ids[3] {
		t.Fatalf("last cursor page: %+v err=%v", last, err)
	}
	after = &repo.ListPosition{ID: last[0].ID, CreatedAt: last[0].CreatedAt}
	end, err := todos.ListByUserIDCursor(ctx, u.ID, after, 3)
	if err != nil || end == nil || len(end) != 0 {
		t.Fatalf("cursor past end: %+v err=%v", end, err)
	}
}
