package todoservice

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/pkg/pagination"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type fakeTodoRepo struct {
	cursorFn func(uuid.UUID, *repo.ListPosition, int32) ([]repo.Todo, error)
	items    []repo.Todo

	// 错误注入：非 nil 时对应方法直接返回该错误，用于覆盖 service 层的内部错误分支。
	countErr  error
	listErr   error
	getErr    error
	createErr error
	updateErr error
	deleteErr error
}

func (r *fakeTodoRepo) ListByUserIDCursor(_ context.Context, uid uuid.UUID, after *repo.ListPosition, limit int32) ([]repo.Todo, error) {
	return r.cursorFn(uid, after, limit)
}

func TestCursorTraversal(t *testing.T) {
	uid := uuid.New()
	at := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.FixedZone("UTC+8", 8*3600))
	first := repo.Todo{ID: uuid.New(), CreatedAt: at}
	second := repo.Todo{ID: uuid.New(), CreatedAt: at.Add(-time.Microsecond)}
	r := &fakeTodoRepo{countErr: errors.New("unexpected count"), listErr: errors.New("unexpected offset")}
	calls := 0
	r.cursorFn = func(owner uuid.UUID, after *repo.ListPosition, limit int32) ([]repo.Todo, error) {
		calls++
		if owner != uid {
			t.Fatal("wrong owner")
		}
		if calls == 1 {
			if after != nil || limit != 2 {
				t.Fatalf("first query: after=%+v limit=%d", after, limit)
			}
			return []repo.Todo{first, second}, nil
		}
		if after == nil || after.ID != first.ID || !after.CreatedAt.Equal(at) || limit != 3 {
			t.Fatalf("next query: after=%+v limit=%d", after, limit)
		}
		return []repo.Todo{second}, nil
	}
	svc := New(r)
	page, err := svc.ListByCursor(t.Context(), uid.String(), "", 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != first.ID.String() || page.NextCursor == "" {
		t.Fatalf("first: %+v err=%v", page, err)
	}
	if _, err := svc.ListByCursor(t.Context(), uuid.NewString(), page.NextCursor, 2); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
		t.Fatalf("cross-user cursor: %v", err)
	}
	last, err := svc.ListByCursor(t.Context(), uid.String(), page.NextCursor, 2)
	if err != nil || len(last.Items) != 1 || last.Items[0].ID != second.ID.String() || last.NextCursor != "" || calls != 2 {
		t.Fatalf("last: %+v err=%v calls=%d", last, err, calls)
	}
}

func TestCursorErrorsAndEmptyPage(t *testing.T) {
	uid := uuid.NewString()
	r := &fakeTodoRepo{}
	svc := New(r)
	for _, tc := range []struct {
		owner, token string
		limit        int
	}{
		{"bad", "", 1}, {uid, "", 0}, {uid, "", 101}, {uid, "bad!", 1},
	} {
		if _, err := svc.ListByCursor(t.Context(), tc.owner, tc.token, tc.limit); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
			t.Errorf("invalid input: %v", err)
		}
	}
	r.cursorFn = func(uuid.UUID, *repo.ListPosition, int32) ([]repo.Todo, error) { return nil, r.listErr }
	page, err := svc.ListByCursor(t.Context(), uid, "", 100)
	if err != nil || page.Items == nil || len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatalf("empty page: %+v err=%v", page, err)
	}
	r.listErr = errors.New("read failed")
	if _, err := svc.ListByCursor(t.Context(), uid, "", 1); !domainerr.IsCode(err, domainerr.CodeInternal) {
		t.Fatalf("repository failure: %v", err)
	}
}

func (r *fakeTodoRepo) CountByUserID(_ context.Context, userID uuid.UUID) (int64, error) {
	if r.countErr != nil {
		return 0, r.countErr
	}
	var count int64
	for _, item := range r.items {
		if item.UserID == userID {
			count++
		}
	}
	return count, nil
}

func (r *fakeTodoRepo) ListByUserIDPaginated(_ context.Context, userID uuid.UUID, limit, offset int32) ([]repo.Todo, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	var filtered []repo.Todo
	for _, item := range r.items {
		if item.UserID == userID {
			filtered = append(filtered, item)
		}
	}

	if offset >= int32(len(filtered)) {
		return []repo.Todo{}, nil
	}

	end := offset + limit
	if end > int32(len(filtered)) {
		end = int32(len(filtered))
	}

	return filtered[offset:end], nil
}

func (r *fakeTodoRepo) GetByIDAndUserID(_ context.Context, id, userID uuid.UUID) (*repo.Todo, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	for _, item := range r.items {
		if item.ID == id && item.UserID == userID {
			return &item, nil
		}
	}
	return nil, repo.ErrNotFound
}

func (r *fakeTodoRepo) Create(_ context.Context, userID uuid.UUID, title string) (*repo.Todo, error) {
	if r.createErr != nil {
		return nil, r.createErr
	}
	item := repo.Todo{
		ID:        uuid.New(),
		UserID:    userID,
		Title:     title,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	r.items = append(r.items, item)
	return &item, nil
}

func (r *fakeTodoRepo) Update(_ context.Context, id, userID uuid.UUID, title *string, done *bool) (*repo.Todo, error) {
	if r.updateErr != nil {
		return nil, r.updateErr
	}
	for i := range r.items {
		if r.items[i].ID == id && r.items[i].UserID == userID {
			// 与真实 repo 一致：只有非 nil 字段被覆盖。
			if title != nil {
				r.items[i].Title = *title
			}
			if done != nil {
				r.items[i].Done = *done
			}
			r.items[i].UpdatedAt = time.Now()
			return &r.items[i], nil
		}
	}
	return nil, repo.ErrNotFound
}

func (r *fakeTodoRepo) Delete(_ context.Context, id, userID uuid.UUID) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	for i := range r.items {
		if r.items[i].ID == id && r.items[i].UserID == userID {
			r.items = append(r.items[:i], r.items[i+1:]...)
			return nil
		}
	}
	return repo.ErrNotFound
}

func TestWithLoggerOption(t *testing.T) {
	svc := New(&fakeTodoRepo{}, WithLogger(zap.NewNop()))
	if svc == nil {
		t.Fatal("expected non-nil service")
	}
}

func TestServiceCreateAndListTodos(t *testing.T) {
	userID := uuid.New()
	svc := New(&fakeTodoRepo{})

	created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "first todo"})
	if e != nil {
		t.Fatalf("create failed: %+v", e)
	}
	if created.Title != "first todo" {
		t.Fatalf("unexpected title: %s", created.Title)
	}

	list, e := svc.List(context.Background(), userID.String(), pagination.Query{Page: 1, PageSize: 20})
	if e != nil {
		t.Fatalf("list failed: %+v", e)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(list.Items))
	}
}

func TestList_InvalidUserID(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	_, e := svc.List(context.Background(), "not-a-uuid", pagination.Query{Page: 1, PageSize: 20})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestList_CountInternalError(t *testing.T) {
	svc := New(&fakeTodoRepo{countErr: errors.New("db down")})

	_, e := svc.List(context.Background(), uuid.New().String(), pagination.Query{Page: 1, PageSize: 20})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestList_ListInternalError(t *testing.T) {
	svc := New(&fakeTodoRepo{listErr: errors.New("db down")})

	_, e := svc.List(context.Background(), uuid.New().String(), pagination.Query{Page: 1, PageSize: 20})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestGet_Success(t *testing.T) {
	userID := uuid.New()
	repoImpl := &fakeTodoRepo{}
	svc := New(repoImpl)

	created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "todo-1"})
	if e != nil {
		t.Fatalf("create failed: %+v", e)
	}

	got, e := svc.Get(context.Background(), userID.String(), created.ID)
	if e != nil {
		t.Fatalf("get failed: %+v", e)
	}
	if got.Title != "todo-1" {
		t.Fatalf("unexpected title: %s", got.Title)
	}
}

func TestGet_NotFound(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	_, e := svc.Get(context.Background(), uuid.New().String(), uuid.New().String())
	if e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestGet_InvalidIDs(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	cases := [][2]string{
		{"not-a-uuid", uuid.New().String()},
		{uuid.New().String(), "not-a-uuid"},
	}
	for _, c := range cases {
		_, e := svc.Get(context.Background(), c[0], c[1])
		if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
			t.Errorf("userID=%q todoID=%q: expected invalid_argument, got %+v", c[0], c[1], e)
		}
	}
}

func TestGet_InternalError(t *testing.T) {
	svc := New(&fakeTodoRepo{getErr: errors.New("db down")})

	_, e := svc.Get(context.Background(), uuid.New().String(), uuid.New().String())
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestCreate_InvalidUserID(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	_, e := svc.Create(context.Background(), "not-a-uuid", &CreateInput{Title: "x"})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestCreate_ValidationErrors(t *testing.T) {
	svc := New(&fakeTodoRepo{})
	userID := uuid.New().String()

	cases := []*CreateInput{nil, {}, {Title: ""}}
	for _, in := range cases {
		_, e := svc.Create(context.Background(), userID, in)
		if e == nil || !domainerr.IsCode(e, domainerr.CodeValidation) {
			t.Errorf("input=%+v: expected validation, got %+v", in, e)
		}
	}
}

func TestCreate_InternalError(t *testing.T) {
	svc := New(&fakeTodoRepo{createErr: errors.New("db down")})

	_, e := svc.Create(context.Background(), uuid.New().String(), &CreateInput{Title: "x"})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestUpdate_Success(t *testing.T) {
	userID := uuid.New()
	repoImpl := &fakeTodoRepo{}
	svc := New(repoImpl)

	created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "old"})
	if e != nil {
		t.Fatalf("create failed: %+v", e)
	}

	title := "new"
	done := true
	updated, e := svc.Update(context.Background(), userID.String(), created.ID, &UpdateInput{Title: &title, Done: &done})
	if e != nil {
		t.Fatalf("update failed: %+v", e)
	}
	if updated.Title != "new" || !updated.Done {
		t.Fatalf("unexpected item: %+v", updated)
	}
}

// TestUpdate_PartialFieldsPreserved 是 PATCH 语义回归：只提供 title 时
// done 必须保持原值，只提供 done 时 title 必须保持原值。
func TestUpdate_PartialFieldsPreserved(t *testing.T) {
	userID := uuid.New()
	svc := New(&fakeTodoRepo{})

	created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "keep"})
	if e != nil {
		t.Fatalf("create failed: %+v", e)
	}
	done := true
	if _, e := svc.Update(context.Background(), userID.String(), created.ID, &UpdateInput{Done: &done}); e != nil {
		t.Fatalf("update done failed: %+v", e)
	}

	// 只改标题：done 不能被重置为 false。
	title := "renamed"
	updated, e := svc.Update(context.Background(), userID.String(), created.ID, &UpdateInput{Title: &title})
	if e != nil {
		t.Fatalf("update title failed: %+v", e)
	}
	if updated.Title != "renamed" || !updated.Done {
		t.Fatalf("partial update reset done: %+v", updated)
	}

	// 只改 done=false：标题保持不变。
	undone := false
	updated, e = svc.Update(context.Background(), userID.String(), created.ID, &UpdateInput{Done: &undone})
	if e != nil {
		t.Fatalf("update done=false failed: %+v", e)
	}
	if updated.Title != "renamed" || updated.Done {
		t.Fatalf("partial update lost title: %+v", updated)
	}
}

func TestUpdate_InvalidIDs(t *testing.T) {
	svc := New(&fakeTodoRepo{})
	done := true

	_, e := svc.Update(context.Background(), "not-a-uuid", uuid.New().String(), &UpdateInput{Done: &done})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestUpdate_ValidationError(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	// 没有任何字段可更新（PATCH 空体）必须显式报错，而不是静默 no-op。
	_, e := svc.Update(context.Background(), uuid.New().String(), uuid.New().String(), &UpdateInput{})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeValidation) {
		t.Fatalf("expected validation, got %+v", e)
	}

	empty := ""
	_, e = svc.Update(context.Background(), uuid.New().String(), uuid.New().String(), &UpdateInput{Title: &empty})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeValidation) {
		t.Fatalf("expected validation for empty title, got %+v", e)
	}
}

func TestUpdate_NotFound(t *testing.T) {
	svc := New(&fakeTodoRepo{})
	done := true

	_, e := svc.Update(context.Background(), uuid.New().String(), uuid.New().String(), &UpdateInput{Done: &done})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestUpdate_InternalError(t *testing.T) {
	svc := New(&fakeTodoRepo{updateErr: errors.New("db down")})
	done := true

	_, e := svc.Update(context.Background(), uuid.New().String(), uuid.New().String(), &UpdateInput{Done: &done})
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}

func TestDelete_Success(t *testing.T) {
	userID := uuid.New()
	repoImpl := &fakeTodoRepo{}
	svc := New(repoImpl)

	created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "to-delete"})
	if e != nil {
		t.Fatalf("create failed: %+v", e)
	}

	if e := svc.Delete(context.Background(), userID.String(), created.ID); e != nil {
		t.Fatalf("delete failed: %+v", e)
	}

	if _, e := svc.Get(context.Background(), userID.String(), created.ID); e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected item to be gone after delete, got %+v", e)
	}
}

func TestDelete_InvalidIDs(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	e := svc.Delete(context.Background(), "not-a-uuid", uuid.New().String())
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestDelete_NotFound(t *testing.T) {
	svc := New(&fakeTodoRepo{})

	e := svc.Delete(context.Background(), uuid.New().String(), uuid.New().String())
	if e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestDelete_InternalError(t *testing.T) {
	svc := New(&fakeTodoRepo{deleteErr: errors.New("db down")})

	e := svc.Delete(context.Background(), uuid.New().String(), uuid.New().String())
	if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
}
