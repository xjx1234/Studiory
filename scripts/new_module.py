#!/usr/bin/env python3
"""scripts/new-module.sh 的实现：校验名称、预检冲突、生成竖切片并运行自检。

设计约束：
- 插入位置使用独立 scaffold 标记，不匹配其他业务模块的实现文本。
- 先完成全部读取、渲染与锚点校验，再落盘；名称/冲突校验失败时仓库保持原样。
- 写盘后执行 gofmt / go build / 目标包 go test / integration tag go vet，失败即报错退出。
"""

from pathlib import Path
import re
import subprocess
import sys
import textwrap

NAME_RE = re.compile(r"^[a-z][a-z0-9]*$")
RESERVED = {"auth", "user", "todo", "admin"}
# Go 关键字会作为 testServer/fakes 的字段名与 map key 渲染（如 type *fakeTypeService），
# 生成后无法通过 gofmt；必须在预检阶段拒绝，保证「校验失败不改动仓库」。
GO_KEYWORDS = {
    "break", "case", "chan", "const", "continue", "default", "defer", "else",
    "fallthrough", "for", "func", "go", "goto", "if", "import", "interface",
    "map", "package", "range", "return", "select", "struct", "switch", "type",
    "var",
}


def die(msg):
    print("ERROR: " + msg, file=sys.stderr)
    sys.exit(1)


def pluralize(word):
    # 只覆盖常见复数规则；不规则名词请换一个模块名或改表名后再手工调整。
    if word.endswith(("s", "x", "z", "ch", "sh")):
        return word + "es"
    if len(word) >= 2 and word.endswith("y") and word[-2] not in "aeiou":
        return word[:-1] + "ies"
    return word + "s"


def pascal(word):
    return word[0].upper() + word[1:]


def rel(root, path):
    try:
        return str(path.relative_to(root))
    except ValueError:
        return str(path)


def render(template, tokens):
    out = template
    for key, value in tokens.items():
        out = out.replace("@" + key + "@", value)
    return out


def max_migration_number(directory, where):
    nums = []
    for p in directory.iterdir():
        if p.is_file() and p.suffix == ".sql":
            m = re.match(r"^(\d{6})_.*\.sql$", p.name)
            if m:
                nums.append(int(m.group(1)))
    if not nums:
        die("%s: 找不到任何 NNNNNN_*.sql 迁移文件" % where)
    return max(nums)


def table_names(sql_text):
    pattern = re.compile(
        r'(?i)CREATE TABLE\s+(?:IF NOT EXISTS\s+)?(?:[`"]?public[`"]?\.)?[`"]?([A-Za-z0-9_]+)[`"]?'
    )
    return set(pattern.findall(sql_text))


# ── 模板 ─────────────────────────────────────────────────────────────────────

REPO_IFACE_TEMPLATE = r"""package repo

import (
    "context"

    "github.com/google/uuid"
)

// @Name@Repo 是 @name@ 模块的数据访问契约；只暴露稳定领域结构，不泄露驱动类型。
type @Name@Repo interface {
    CountByUserID(ctx context.Context, userID uuid.UUID) (int64, error)
    ListByUserIDPaginated(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]@Name@, error)
    ListByUserIDCursor(ctx context.Context, userID uuid.UUID, after *ListPosition, limit int32) ([]@Name@, error)
    GetByIDAndUserID(ctx context.Context, id, userID uuid.UUID) (*@Name@, error)
    Create(ctx context.Context, userID uuid.UUID, title string) (*@Name@, error)
    // Update 是部分更新（PATCH）：nil 表示该字段未提供、保持原值；
    // 两者都为 nil 时只推进 updated_at。
    Update(ctx context.Context, id, userID uuid.UUID, title *string, done *bool) (*@Name@, error)
    Delete(ctx context.Context, id, userID uuid.UUID) error
}
"""

REPO_TYPE_TEMPLATE = r"""// @Name@ 业务模块实体（初始模板由 make new-module 生成，按领域需要调整字段）。
type @Name@ struct {
    ID        uuid.UUID
    UserID    uuid.UUID
    Title     string
    Done      bool
    CreatedAt time.Time
    UpdatedAt time.Time
}
"""

MODEL_TEMPLATE = r"""type @name@Row struct {
    bun.BaseModel `bun:"table:@plural@,alias:@alias@"`

    ID        uuid.UUID `bun:"id,pk"`
    UserID    uuid.UUID `bun:"user_id"`
    Title     string    `bun:"title"`
    Done      bool      `bun:"done"`
    CreatedAt time.Time `bun:"created_at"`
    UpdatedAt time.Time `bun:"updated_at"`
}

func (r *@name@Row) toRepo() *repo.@Name@ {
    return &repo.@Name@{
        ID:        r.ID,
        UserID:    r.UserID,
        Title:     r.Title,
        Done:      r.Done,
        CreatedAt: r.CreatedAt,
        UpdatedAt: r.UpdatedAt,
    }
}
"""

BUN_REPO_TEMPLATE = r"""package bunstore

import (
    "context"

    "@module@/internal/repo"

    "github.com/google/uuid"
    "github.com/uptrace/bun"
)

// @name@Repo 不接事务：repo.Storage 没有 @Plural@ 的事务入口。
type @name@Repo struct {
    idb bun.IDB
    d   Dialect
}

var _ repo.@Name@Repo = (*@name@Repo)(nil)

// CountByUserID 无 not-found 语义，错误不包装。
func (r *@name@Repo) CountByUserID(ctx context.Context, userID uuid.UUID) (int64, error) {
    return r.idb.NewSelect().
        Model((*@name@Row)(nil)).
        Where("user_id = ?", userID).
        Count(ctx)
}

// ListByUserIDPaginated 按 created_at DESC, id DESC 排序；空集返回空切片而非 ErrNotFound。
func (r *@name@Repo) ListByUserIDPaginated(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]repo.@Name@, error) {
    return r.listByUserID(ctx, userID, nil, limit, offset)
}

// ListByUserIDCursor 只使用严格降序边界；不查总数，不依赖游标行仍存在。
func (r *@name@Repo) ListByUserIDCursor(ctx context.Context, userID uuid.UUID, after *repo.ListPosition, limit int32) ([]repo.@Name@, error) {
    return r.listByUserID(ctx, userID, after, limit, 0)
}

func (r *@name@Repo) listByUserID(ctx context.Context, userID uuid.UUID, after *repo.ListPosition, limit, offset int32) ([]repo.@Name@, error) {
    if limit <= 0 {
        return []repo.@Name@{}, nil
    }
    rows := make([]*@name@Row, 0)
    q := r.idb.NewSelect().Model(&rows).Where("user_id = ?", userID)
    if after != nil {
        r.d.seekCreatedAtID(q, *after)
    } else if offset > 0 {
        q.Offset(int64(offset))
    }
    err := q.Order("created_at DESC", "id DESC").Limit(int64(limit)).Scan(ctx)
    if err != nil {
        return nil, err
    }

    items := make([]repo.@Name@, 0, len(rows))
    for _, row := range rows {
        items = append(items, *row.toRepo())
    }
    return items, nil
}

func (r *@name@Repo) GetByIDAndUserID(ctx context.Context, id, userID uuid.UUID) (*repo.@Name@, error) {
    return get@Name@ByIDAndUserIDOn(ctx, r.idb, r.d, id, userID)
}

func get@Name@ByIDAndUserIDOn(ctx context.Context, idb bun.IDB, d Dialect, id, userID uuid.UUID) (*repo.@Name@, error) {
    row := new(@name@Row)
    if err := idb.NewSelect().
        Model(row).
        Where("id = ?", id).
        Where("user_id = ?", userID).
        Limit(1).
        Scan(ctx); err != nil {
        return nil, wrapErr(d, err)
    }
    return row.toRepo(), nil
}

// Create 统一写路径：客户端 UUID + 显式列，created_at/updated_at 交给库默认（ADR 0002 决策 3）。
func (r *@name@Repo) Create(ctx context.Context, userID uuid.UUID, title string) (*repo.@Name@, error) {
    row := &@name@Row{ID: uuid.New(), UserID: userID, Title: title}
    _, err := r.idb.NewInsert().
        Model(row).
        Column("id", "user_id", "title").
        Exec(ctx)
    if err != nil {
        return nil, wrapErr(r.d, err)
    }
    return get@Name@ByIDAndUserIDOn(ctx, r.idb, r.d, row.ID, userID)
}

// Update 是部分更新（PATCH）：只 SET 非 nil 的列，始终推进 updated_at；
// 值未变化的 no-op 更新也通过回查返回行，回查带 user_id 守卫。
func (r *@name@Repo) Update(ctx context.Context, id, userID uuid.UUID, title *string, done *bool) (*repo.@Name@, error) {
    q := r.idb.NewUpdate().
        Model((*@name@Row)(nil)).
        Set("updated_at = "+r.d.updatedAtExpr()).
        Where("id = ?", id).
        Where("user_id = ?", userID)
    if title != nil {
        q = q.Set("title = ?", *title)
    }
    if done != nil {
        q = q.Set("done = ?", *done)
    }
    if _, err := q.Exec(ctx); err != nil {
        return nil, wrapErr(r.d, err)
    }
    return get@Name@ByIDAndUserIDOn(ctx, r.idb, r.d, id, userID)
}

// Delete 按 RowsAffected 判不存在（ADR 0002 决策 3：仅 CAS/DELETE 用 RowsAffected）。
func (r *@name@Repo) Delete(ctx context.Context, id, userID uuid.UUID) error {
    res, err := r.idb.NewDelete().
        Model((*@name@Row)(nil)).
        Where("id = ?", id).
        Where("user_id = ?", userID).
        Exec(ctx)
    if err != nil {
        return wrapErr(r.d, err)
    }
    n, err := res.RowsAffected()
    if err != nil {
        return err
    }
    if n == 0 {
        return repo.ErrNotFound
    }
    return nil
}
"""

BUN_LIST_TEST_TEMPLATE = r"""package bunstore

import "testing"

func Test@Name@ListSQL(t *testing.T) {
    eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
        CheckOwnedListSQL(t, s, r, s.@Plural@())
    })
}
"""

SERVICE_TEMPLATE = r"""package @name@service

import (
    "context"
    "errors"

    "@module@/internal/repo"
    baseservice "@module@/internal/service"
    "@module@/internal/service/domainerr"
    "@module@/pkg/pagination"

    "go.uber.org/zap"
)

// 初始模板由 make new-module 生成；按领域调整字段、校验与日志文案。

// Item 对外返回的 @name@ 结构。字段命名与全站一致使用 snake_case。
type Item struct {
    ID        string `json:"id"`
    Title     string `json:"title"`
    Done      bool   `json:"done"`
    CreatedAt string `json:"created_at"`
    UpdatedAt string `json:"updated_at"`
}

// CreateInput 创建 @name@。
type CreateInput struct {
    Title string
}

// UpdateInput 更新 @name@（PATCH 语义）：nil 表示未提供、保持原值；
// 显式传空串/零值的指针才会覆盖。两者都为 nil 由 service 拒绝。
type UpdateInput struct {
    Title *string
    Done  *bool
}

// Service 是 @name@ 模块业务入口。
//
// 错误一律返回 domainerr（Code + cause），不感知 HTTP 状态码与 i18n；
// 映射集中在 internal/http/errors.go。
type Service interface {
    List(ctx context.Context, userID string, page pagination.Query) (pagination.List[Item], error)
    ListByCursor(ctx context.Context, userID, token string, limit int) (pagination.CursorPage[Item], error)
    Get(ctx context.Context, userID, @name@ID string) (*Item, error)
    Create(ctx context.Context, userID string, in *CreateInput) (*Item, error)
    Update(ctx context.Context, userID, @name@ID string, in *UpdateInput) (*Item, error)
    Delete(ctx context.Context, userID, @name@ID string) error
}

type serviceImpl struct {
    baseservice.LogSupport

    items repo.@Name@Repo
}

type Option func(*serviceImpl)

func New(items repo.@Name@Repo, opts ...Option) Service {
    s := &serviceImpl{items: items}
    for _, opt := range opts {
        opt(s)
    }
    return s
}

func WithLogger(logger *zap.Logger) Option {
    return func(s *serviceImpl) {
        s.SetLogger(logger)
    }
}

func (s *serviceImpl) List(ctx context.Context, userID string, page pagination.Query) (pagination.List[Item], error) {
    uid, err := baseservice.ParseUUIDError(userID)
    if err != nil {
        return pagination.List[Item]{}, err
    }

    total, err := s.items.CountByUserID(ctx, uid)
    if err != nil {
        s.LogInternal(ctx, "List count @plural@", err, baseservice.UserIDField(userID))
        return pagination.List[Item]{}, domainerr.Wrap(domainerr.CodeInternal, "count @plural@", err)
    }

    limit := page.LimitInt32()
    offset := page.OffsetInt32()
    rows, err := s.items.ListByUserIDPaginated(ctx, uid, limit, offset)
    if err != nil {
        s.LogInternal(ctx, "List @plural@", err, baseservice.UserIDField(userID))
        return pagination.List[Item]{}, domainerr.Wrap(domainerr.CodeInternal, "list @plural@", err)
    }

    items := make([]Item, 0, len(rows))
    for i := range rows {
        items = append(items, toItem(&rows[i]))
    }

    return pagination.NewList(items, page, total), nil
}

func (s *serviceImpl) ListByCursor(ctx context.Context, userID, token string, limit int) (pagination.CursorPage[Item], error) {
    var page pagination.CursorPage[Item]
    uid, err := baseservice.ParseUUIDError(userID)
    if err != nil {
        return page, err
    }
    if limit < 1 || limit > pagination.MaxPageSize {
        return page, domainerr.New(domainerr.CodeInvalidArgument, "invalid cursor limit")
    }
    scope := baseservice.OwnedCursorScope("@plural@", uid)
    after, err := scope.Decode(token)
    if err != nil {
        return page, err
    }
    rows, err := s.items.ListByUserIDCursor(ctx, uid, after, int32(limit+1))
    if err != nil {
        s.LogInternal(ctx, "ListByCursor @plural@", err, baseservice.UserIDField(userID))
        return page, domainerr.Wrap(domainerr.CodeInternal, "list @plural@ by cursor", err)
    }
    if len(rows) > limit {
        rows = rows[:limit]
        last := rows[limit-1]
        page.NextCursor = scope.Encode(repo.ListPosition{CreatedAt: last.CreatedAt, ID: last.ID})
    }
    page.Items = make([]Item, 0, len(rows))
    for i := range rows {
        page.Items = append(page.Items, toItem(&rows[i]))
    }
    return page, nil
}

func (s *serviceImpl) Get(ctx context.Context, userID, @name@ID string) (*Item, error) {
    uid, id, err := baseservice.ParseUUIDPairError(userID, @name@ID)
    if err != nil {
        return nil, err
    }

    row, err := s.items.GetByIDAndUserID(ctx, id, uid)
    if err != nil {
        if errors.Is(err, repo.ErrNotFound) {
            return nil, domainerr.Wrap(domainerr.CodeNotFound, "@name@ not found", err)
        }
        s.LogInternal(ctx, "Get @name@", err, baseservice.UserIDField(userID), zap.String("@name@_id", @name@ID))
        return nil, domainerr.Wrap(domainerr.CodeInternal, "get @name@", err)
    }
    item := toItem(row)
    return &item, nil
}

func (s *serviceImpl) Create(ctx context.Context, userID string, in *CreateInput) (*Item, error) {
    uid, err := baseservice.ParseUUIDError(userID)
    if err != nil {
        return nil, err
    }
    if in == nil || in.Title == "" {
        return nil, domainerr.New(domainerr.CodeValidation, "title is required")
    }

    row, err := s.items.Create(ctx, uid, in.Title)
    if err != nil {
        s.LogInternal(ctx, "Create @name@", err, baseservice.UserIDField(userID))
        return nil, domainerr.Wrap(domainerr.CodeInternal, "create @name@", err)
    }
    item := toItem(row)
    return &item, nil
}

func (s *serviceImpl) Update(ctx context.Context, userID, @name@ID string, in *UpdateInput) (*Item, error) {
    uid, id, err := baseservice.ParseUUIDPairError(userID, @name@ID)
    if err != nil {
        return nil, err
    }
    if in == nil || (in.Title == nil && in.Done == nil) {
        return nil, domainerr.New(domainerr.CodeValidation, "at least one of title or done is required")
    }
    if in.Title != nil && *in.Title == "" {
        return nil, domainerr.New(domainerr.CodeValidation, "title must not be empty")
    }

    row, err := s.items.Update(ctx, id, uid, in.Title, in.Done)
    if err != nil {
        if errors.Is(err, repo.ErrNotFound) {
            return nil, domainerr.Wrap(domainerr.CodeNotFound, "@name@ not found", err)
        }
        s.LogInternal(ctx, "Update @name@", err, baseservice.UserIDField(userID), zap.String("@name@_id", @name@ID))
        return nil, domainerr.Wrap(domainerr.CodeInternal, "update @name@", err)
    }
    item := toItem(row)
    return &item, nil
}

func (s *serviceImpl) Delete(ctx context.Context, userID, @name@ID string) error {
    uid, id, err := baseservice.ParseUUIDPairError(userID, @name@ID)
    if err != nil {
        return err
    }

    err = s.items.Delete(ctx, id, uid)
    if err != nil {
        if errors.Is(err, repo.ErrNotFound) {
            return domainerr.Wrap(domainerr.CodeNotFound, "@name@ not found", err)
        }
        s.LogInternal(ctx, "Delete @name@", err, baseservice.UserIDField(userID), zap.String("@name@_id", @name@ID))
        return domainerr.Wrap(domainerr.CodeInternal, "delete @name@", err)
    }
    return nil
}

func toItem(row *repo.@Name@) Item {
    return Item{
        ID:        row.ID.String(),
        Title:     row.Title,
        Done:      row.Done,
        CreatedAt: row.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
        UpdatedAt: row.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
    }
}
"""

SERVICE_TEST_TEMPLATE = r"""package @name@service

import (
    "context"
    "errors"
    "testing"
    "time"

    "@module@/internal/repo"
    "@module@/internal/service/domainerr"
    "@module@/pkg/pagination"

    "github.com/google/uuid"
    "go.uber.org/zap"
)

type fake@Name@Repo struct {
    cursorFn func(uuid.UUID, *repo.ListPosition, int32) ([]repo.@Name@, error)
    items []repo.@Name@

    // 错误注入：非 nil 时对应方法直接返回该错误，用于覆盖 service 层的内部错误分支。
    countErr  error
    listErr   error
    getErr    error
    createErr error
    updateErr error
    deleteErr error
}

func (r *fake@Name@Repo) ListByUserIDCursor(_ context.Context, uid uuid.UUID, after *repo.ListPosition, limit int32) ([]repo.@Name@, error) {
    return r.cursorFn(uid, after, limit)
}

func TestCursorTraversal(t *testing.T) {
    uid := uuid.New()
    at := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.FixedZone("UTC+8", 8*3600))
    first := repo.@Name@{ID: uuid.New(), CreatedAt: at}
    second := repo.@Name@{ID: uuid.New(), CreatedAt: at.Add(-time.Microsecond)}
    r := &fake@Name@Repo{countErr: errors.New("unexpected count"), listErr: errors.New("unexpected offset")}
    calls := 0
    r.cursorFn = func(owner uuid.UUID, after *repo.ListPosition, limit int32) ([]repo.@Name@, error) {
        calls++
        if owner != uid {
            t.Fatal("wrong owner")
        }
        if calls == 1 {
            if after != nil || limit != 2 {
                t.Fatalf("first query: after=%+v limit=%d", after, limit)
            }
            return []repo.@Name@{first, second}, nil
        }
        if after == nil || after.ID != first.ID || !after.CreatedAt.Equal(at) || limit != 3 {
            t.Fatalf("next query: after=%+v limit=%d", after, limit)
        }
        return []repo.@Name@{second}, nil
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
    r := &fake@Name@Repo{}
    svc := New(r)
    for _, tc := range []struct{owner, token string; limit int}{
        {"bad", "", 1}, {uid, "", 0}, {uid, "", 101}, {uid, "bad!", 1},
    } {
        if _, err := svc.ListByCursor(t.Context(), tc.owner, tc.token, tc.limit); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
            t.Errorf("invalid input: %v", err)
        }
    }
    r.cursorFn = func(uuid.UUID, *repo.ListPosition, int32) ([]repo.@Name@, error) { return nil, r.listErr }
    page, err := svc.ListByCursor(t.Context(), uid, "", 100)
    if err != nil || page.Items == nil || len(page.Items) != 0 || page.NextCursor != "" {
        t.Fatalf("empty page: %+v err=%v", page, err)
    }
    r.listErr = errors.New("read failed")
    if _, err := svc.ListByCursor(t.Context(), uid, "", 1); !domainerr.IsCode(err, domainerr.CodeInternal) {
        t.Fatalf("repository failure: %v", err)
    }
}

func (r *fake@Name@Repo) CountByUserID(_ context.Context, userID uuid.UUID) (int64, error) {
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

func (r *fake@Name@Repo) ListByUserIDPaginated(_ context.Context, userID uuid.UUID, limit, offset int32) ([]repo.@Name@, error) {
    if r.listErr != nil {
        return nil, r.listErr
    }
    var filtered []repo.@Name@
    for _, item := range r.items {
        if item.UserID == userID {
            filtered = append(filtered, item)
        }
    }

    if offset >= int32(len(filtered)) {
        return []repo.@Name@{}, nil
    }

    end := offset + limit
    if end > int32(len(filtered)) {
        end = int32(len(filtered))
    }

    return filtered[offset:end], nil
}

func (r *fake@Name@Repo) GetByIDAndUserID(_ context.Context, id, userID uuid.UUID) (*repo.@Name@, error) {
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

func (r *fake@Name@Repo) Create(_ context.Context, userID uuid.UUID, title string) (*repo.@Name@, error) {
    if r.createErr != nil {
        return nil, r.createErr
    }
    item := repo.@Name@{
        ID:        uuid.New(),
        UserID:    userID,
        Title:     title,
        CreatedAt: time.Now(),
        UpdatedAt: time.Now(),
    }
    r.items = append(r.items, item)
    return &item, nil
}

func (r *fake@Name@Repo) Update(_ context.Context, id, userID uuid.UUID, title *string, done *bool) (*repo.@Name@, error) {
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

func (r *fake@Name@Repo) Delete(_ context.Context, id, userID uuid.UUID) error {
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
    svc := New(&fake@Name@Repo{}, WithLogger(zap.NewNop()))
    if svc == nil {
        t.Fatal("expected non-nil service")
    }
}

func TestServiceCreateAndList@Plural@(t *testing.T) {
    userID := uuid.New()
    svc := New(&fake@Name@Repo{})

    created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "first @name@"})
    if e != nil {
        t.Fatalf("create failed: %+v", e)
    }
    if created.Title != "first @name@" {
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
    svc := New(&fake@Name@Repo{})

    _, e := svc.List(context.Background(), "not-a-uuid", pagination.Query{Page: 1, PageSize: 20})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
        t.Fatalf("expected invalid_argument, got %+v", e)
    }
}

func TestList_CountInternalError(t *testing.T) {
    svc := New(&fake@Name@Repo{countErr: errors.New("db down")})

    _, e := svc.List(context.Background(), uuid.New().String(), pagination.Query{Page: 1, PageSize: 20})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
        t.Fatalf("expected internal, got %+v", e)
    }
}

func TestList_ListInternalError(t *testing.T) {
    svc := New(&fake@Name@Repo{listErr: errors.New("db down")})

    _, e := svc.List(context.Background(), uuid.New().String(), pagination.Query{Page: 1, PageSize: 20})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
        t.Fatalf("expected internal, got %+v", e)
    }
}

func TestGet_Success(t *testing.T) {
    userID := uuid.New()
    svc := New(&fake@Name@Repo{})

    created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "@name@-1"})
    if e != nil {
        t.Fatalf("create failed: %+v", e)
    }

    got, e := svc.Get(context.Background(), userID.String(), created.ID)
    if e != nil {
        t.Fatalf("get failed: %+v", e)
    }
    if got.Title != "@name@-1" {
        t.Fatalf("unexpected title: %s", got.Title)
    }
}

func TestGet_NotFound(t *testing.T) {
    svc := New(&fake@Name@Repo{})

    _, e := svc.Get(context.Background(), uuid.New().String(), uuid.New().String())
    if e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
        t.Fatalf("expected not_found, got %+v", e)
    }
}

func TestGet_InvalidIDs(t *testing.T) {
    svc := New(&fake@Name@Repo{})

    cases := [][2]string{
        {"not-a-uuid", uuid.New().String()},
        {uuid.New().String(), "not-a-uuid"},
    }
    for _, c := range cases {
        _, e := svc.Get(context.Background(), c[0], c[1])
        if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
            t.Errorf("userID=%q @name@ID=%q: expected invalid_argument, got %+v", c[0], c[1], e)
        }
    }
}

func TestGet_InternalError(t *testing.T) {
    svc := New(&fake@Name@Repo{getErr: errors.New("db down")})

    _, e := svc.Get(context.Background(), uuid.New().String(), uuid.New().String())
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
        t.Fatalf("expected internal, got %+v", e)
    }
}

func TestCreate_InvalidUserID(t *testing.T) {
    svc := New(&fake@Name@Repo{})

    _, e := svc.Create(context.Background(), "not-a-uuid", &CreateInput{Title: "x"})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
        t.Fatalf("expected invalid_argument, got %+v", e)
    }
}

func TestCreate_ValidationErrors(t *testing.T) {
    svc := New(&fake@Name@Repo{})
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
    svc := New(&fake@Name@Repo{createErr: errors.New("db down")})

    _, e := svc.Create(context.Background(), uuid.New().String(), &CreateInput{Title: "x"})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
        t.Fatalf("expected internal, got %+v", e)
    }
}

func TestUpdate_Success(t *testing.T) {
    userID := uuid.New()
    svc := New(&fake@Name@Repo{})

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
    svc := New(&fake@Name@Repo{})

    created, e := svc.Create(context.Background(), userID.String(), &CreateInput{Title: "keep"})
    if e != nil {
        t.Fatalf("create failed: %+v", e)
    }
    done := true
    if _, e := svc.Update(context.Background(), userID.String(), created.ID, &UpdateInput{Done: &done}); e != nil {
        t.Fatalf("update done failed: %+v", e)
    }

    title := "renamed"
    updated, e := svc.Update(context.Background(), userID.String(), created.ID, &UpdateInput{Title: &title})
    if e != nil {
        t.Fatalf("update title failed: %+v", e)
    }
    if updated.Title != "renamed" || !updated.Done {
        t.Fatalf("partial update reset done: %+v", updated)
    }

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
    svc := New(&fake@Name@Repo{})
    done := true

    _, e := svc.Update(context.Background(), "not-a-uuid", uuid.New().String(), &UpdateInput{Done: &done})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
        t.Fatalf("expected invalid_argument, got %+v", e)
    }
}

func TestUpdate_ValidationError(t *testing.T) {
    svc := New(&fake@Name@Repo{})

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
    svc := New(&fake@Name@Repo{})
    done := true

    _, e := svc.Update(context.Background(), uuid.New().String(), uuid.New().String(), &UpdateInput{Done: &done})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
        t.Fatalf("expected not_found, got %+v", e)
    }
}

func TestUpdate_InternalError(t *testing.T) {
    svc := New(&fake@Name@Repo{updateErr: errors.New("db down")})
    done := true

    _, e := svc.Update(context.Background(), uuid.New().String(), uuid.New().String(), &UpdateInput{Done: &done})
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
        t.Fatalf("expected internal, got %+v", e)
    }
}

func TestDelete_Success(t *testing.T) {
    userID := uuid.New()
    svc := New(&fake@Name@Repo{})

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
    svc := New(&fake@Name@Repo{})

    e := svc.Delete(context.Background(), "not-a-uuid", uuid.New().String())
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
        t.Fatalf("expected invalid_argument, got %+v", e)
    }
}

func TestDelete_NotFound(t *testing.T) {
    svc := New(&fake@Name@Repo{})

    e := svc.Delete(context.Background(), uuid.New().String(), uuid.New().String())
    if e == nil || !domainerr.IsCode(e, domainerr.CodeNotFound) {
        t.Fatalf("expected not_found, got %+v", e)
    }
}

func TestDelete_InternalError(t *testing.T) {
    svc := New(&fake@Name@Repo{deleteErr: errors.New("db down")})

    e := svc.Delete(context.Background(), uuid.New().String(), uuid.New().String())
    if e == nil || !domainerr.IsCode(e, domainerr.CodeInternal) {
        t.Fatalf("expected internal, got %+v", e)
    }
}
"""

HANDLER_TEMPLATE = r"""package http

import (
    @name@service "@module@/internal/service/@name@"
    "@module@/pkg/errcode"
    "@module@/pkg/pagination"
    "@module@/pkg/request"
    "@module@/pkg/resp"

    "github.com/gin-gonic/gin"
)

type User@Name@Handler struct {
    svc @name@service.Service
}

func NewUser@Name@Handler(svc @name@service.Service) *User@Name@Handler {
    return &User@Name@Handler{svc: svc}
}

type create@Name@Req struct {
    Title string `json:"title" binding:"required,min=1,max=200"`
}

// update@Name@Req 是 PATCH 请求体：两个字段都是可选的指针，
// 用于区分「未提供（nil，保持原值）」与「显式传值（含 done=false）」。
type update@Name@Req struct {
    Title *string `json:"title" binding:"omitempty,min=1,max=200"`
    Done  *bool   `json:"done"`
}

type @name@IDParam struct {
    ID string `uri:"id" binding:"required,uuid"`
}

// List GET /api/v1/user/@plural@
func (h *User@Name@Handler) List(c *gin.Context) {
    userID, ok := mustUserID(c)
    if !ok {
        return
    }

    page := pagination.ParseQuery(c)
    list, e := h.svc.List(c.Request.Context(), userID, page)
    if e != nil {
        failDomain(c, e)
        return
    }
    resp.OK(c, list)
}

// ListByCursor GET /api/v1/user/@plural@/cursor
func (h *User@Name@Handler) ListByCursor(c *gin.Context) {
    userID, ok := mustUserID(c)
    if !ok {
        return
    }
    token, limit, ok := pagination.ParseCursorQuery(c)
    if !ok {
        resp.Fail(c, errcode.ErrBadRequest)
        return
    }
    page, err := h.svc.ListByCursor(c.Request.Context(), userID, token, limit)
    if err != nil {
        failDomain(c, err)
        return
    }
    resp.OK(c, page)
}

// Create POST /api/v1/user/@plural@
func (h *User@Name@Handler) Create(c *gin.Context) {
    userID, ok := mustUserID(c)
    if !ok {
        return
    }

    var req create@Name@Req
    if !request.Bind(c, &req) {
        return
    }

    item, e := h.svc.Create(c.Request.Context(), userID, &@name@service.CreateInput{
        Title: req.Title,
    })
    if e != nil {
        failDomain(c, e)
        return
    }
    resp.OK(c, item)
}

// Get GET /api/v1/user/@plural@/:id
func (h *User@Name@Handler) Get(c *gin.Context) {
    userID, ok := mustUserID(c)
    if !ok {
        return
    }

    var param @name@IDParam
    if !request.BindURI(c, &param) {
        return
    }

    item, e := h.svc.Get(c.Request.Context(), userID, param.ID)
    if e != nil {
        failDomain(c, e)
        return
    }
    resp.OK(c, item)
}

// Update PATCH /api/v1/user/@plural@/:id
func (h *User@Name@Handler) Update(c *gin.Context) {
    userID, ok := mustUserID(c)
    if !ok {
        return
    }

    var param @name@IDParam
    if !request.BindURI(c, &param) {
        return
    }

    var req update@Name@Req
    if !request.Bind(c, &req) {
        return
    }
    // 没有任何字段的 PATCH 没有可更新的内容：在边界直接拒绝，
    // 避免一次无意义的写库（service 层保留同样的校验兜底）。
    if req.Title == nil && req.Done == nil {
        resp.Fail(c, errcode.ErrValidation)
        return
    }

    item, e := h.svc.Update(c.Request.Context(), userID, param.ID, &@name@service.UpdateInput{
        Title: req.Title,
        Done:  req.Done,
    })
    if e != nil {
        failDomain(c, e)
        return
    }
    resp.OK(c, item)
}

// Delete DELETE /api/v1/user/@plural@/:id
func (h *User@Name@Handler) Delete(c *gin.Context) {
    userID, ok := mustUserID(c)
    if !ok {
        return
    }

    var param @name@IDParam
    if !request.BindURI(c, &param) {
        return
    }

    if e := h.svc.Delete(c.Request.Context(), userID, param.ID); e != nil {
        failDomain(c, e)
        return
    }
    resp.OK(c, nil)
}
"""

HANDLER_TEST_TEMPLATE = r"""package http

import (
    "context"
    "net/http"
    "testing"

    "@module@/internal/repo"
    "@module@/internal/service/domainerr"
    @name@service "@module@/internal/service/@name@"
    "@module@/pkg/errcode"
    "@module@/pkg/pagination"
)

func Test@Name@CursorParameters(t *testing.T) {
    r, ts := newTestServer(t)
    const route = "/api/v1/user/@plural@/cursor"
    calls := 0
    ts.@name@.cursorFn = func(_ context.Context, userID, token string, limit int) (pagination.CursorPage[@name@service.Item], error) {
        calls++
        if userID != authedUser || token != "next" || limit != 7 {
            t.Fatalf("unexpected params: %s %s %d", userID, token, limit)
        }
        return pagination.CursorPage[@name@service.Item]{Items: []@name@service.Item{}}, nil
    }
    w, body := doJSON(t, r, http.MethodGet, route, nil)
    assertStatusCode(t, w, body, http.StatusUnauthorized, errcode.ErrUnauthorized.Code)
    w, body = doJSON(t, r, http.MethodGet, route+"?page=2", nil, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrBadRequest.Code)
    w, body = doJSON(t, r, http.MethodGet, route+"?cursor=next&limit=7", nil, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusOK, 0)
    if calls != 1 {
        t.Fatalf("cursor calls: %d", calls)
    }
}

func TestCreate@Name@_Success(t *testing.T) {
    r, _ := newTestServer(t)
    w, body := doJSON(t, r, http.MethodPost, "/api/v1/user/@plural@", map[string]any{
        "title": "demo",
    }, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusOK, 0)
}

func TestCreate@Name@_ValidationError(t *testing.T) {
    r, _ := newTestServer(t)
    w, body := doJSON(t, r, http.MethodPost, "/api/v1/user/@plural@", map[string]any{
        "title": "",
    }, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestGet@Name@_NotFound(t *testing.T) {
    r, ts := newTestServer(t)
    ts.@name@.getFn = func(context.Context, string, string) (*@name@service.Item, error) {
        return nil, domainerr.New(domainerr.CodeNotFound, "@name@ not found")
    }
    w, body := doJSON(t, r, http.MethodGet,
        "/api/v1/user/@plural@/11111111-1111-1111-1111-111111111111", nil, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusNotFound, errcode.ErrNotFound.Code)
}

func TestGet@Name@_InvalidUUID(t *testing.T) {
    r, _ := newTestServer(t)
    w, body := doJSON(t, r, http.MethodGet, "/api/v1/user/@plural@/not-a-uuid", nil, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusBadRequest, errcode.ErrValidation.Code)
}

func TestDelete@Name@_Success(t *testing.T) {
    r, _ := newTestServer(t)
    w, body := doJSON(t, r, http.MethodDelete,
        "/api/v1/user/@plural@/11111111-1111-1111-1111-111111111111", nil, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusOK, 0)
}

// TestUpdate@Name@_Partial 固定 PATCH 语义：只传 title 时，
// service 收到的 Done 必须是 nil（未提供），不能是 bool 零值 false。
func TestUpdate@Name@_Partial(t *testing.T) {
    r, ts := newTestServer(t)
    var got *@name@service.UpdateInput
    ts.@name@.updateFn = func(_ context.Context, _, @name@ID string, in *@name@service.UpdateInput) (*@name@service.Item, error) {
        got = in
        return &@name@service.Item{ID: @name@ID, Title: "renamed", Done: true}, nil
    }

    w, body := doJSON(t, r, http.MethodPatch,
        "/api/v1/user/@plural@/11111111-1111-1111-1111-111111111111",
        map[string]any{"title": "renamed"}, authHeaders(repo.RoleUser)...)
    assertStatusCode(t, w, body, http.StatusOK, 0)

    if got == nil || got.Title == nil || *got.Title != "renamed" {
        t.Fatalf("title 未按请求传入: %+v", got)
    }
    if got.Done != nil {
        t.Fatalf("done 未提供却被传成 %v（会把原本 true 的 done 静默重置）", *got.Done)
    }
}
"""

FAKE_TEMPLATE = r"""
// ── fake@Name@Service ──────────────────────────────────────────────────────────

type fake@Name@Service struct {
    cursorFn func(context.Context, string, string, int) (pagination.CursorPage[@name@service.Item], error)
    listFn   func(ctx context.Context, userID string, page pagination.Query) (pagination.List[@name@service.Item], error)
    getFn    func(ctx context.Context, userID, @name@ID string) (*@name@service.Item, error)
    createFn func(ctx context.Context, userID string, in *@name@service.CreateInput) (*@name@service.Item, error)
    updateFn func(ctx context.Context, userID, @name@ID string, in *@name@service.UpdateInput) (*@name@service.Item, error)
    deleteFn func(ctx context.Context, userID, @name@ID string) error
}

var _ @name@service.Service = (*fake@Name@Service)(nil)

func (f *fake@Name@Service) List(ctx context.Context, userID string, page pagination.Query) (pagination.List[@name@service.Item], error) {
    if f.listFn != nil {
        return f.listFn(ctx, userID, page)
    }
    return pagination.List[@name@service.Item]{Items: []@name@service.Item{}, Total: 0}, nil
}

func (f *fake@Name@Service) ListByCursor(ctx context.Context, userID, token string, limit int) (pagination.CursorPage[@name@service.Item], error) {
    if f.cursorFn != nil {
        return f.cursorFn(ctx, userID, token, limit)
    }
    return pagination.CursorPage[@name@service.Item]{Items: []@name@service.Item{}}, nil
}

func (f *fake@Name@Service) Get(ctx context.Context, userID, @name@ID string) (*@name@service.Item, error) {
    if f.getFn != nil {
        return f.getFn(ctx, userID, @name@ID)
    }
    return &@name@service.Item{ID: @name@ID, Title: "demo"}, nil
}

func (f *fake@Name@Service) Create(ctx context.Context, userID string, in *@name@service.CreateInput) (*@name@service.Item, error) {
    if f.createFn != nil {
        return f.createFn(ctx, userID, in)
    }
    return &@name@service.Item{ID: "@name@-1", Title: in.Title}, nil
}

func (f *fake@Name@Service) Update(ctx context.Context, userID, @name@ID string, in *@name@service.UpdateInput) (*@name@service.Item, error) {
    if f.updateFn != nil {
        return f.updateFn(ctx, userID, @name@ID, in)
    }
    item := &@name@service.Item{ID: @name@ID, Title: "demo"}
    if in.Title != nil {
        item.Title = *in.Title
    }
    if in.Done != nil {
        item.Done = *in.Done
    }
    return item, nil
}

func (f *fake@Name@Service) Delete(ctx context.Context, userID, @name@ID string) error {
    if f.deleteFn != nil {
        return f.deleteFn(ctx, userID, @name@ID)
    }
    return nil
}
"""

MODULE_BLOCK_TEMPLATE = r"""// @Name@Module 注册 /user/@plural@（初始模板由 make new-module 生成，需登录 + 用户级限流）。
type @Name@Module struct {
    Svc       @name@service.Service
    Auth      gin.HandlerFunc
    RateLimit gin.HandlerFunc
}

func (m @Name@Module) Name() string { return "@name@" }

func (m @Name@Module) Register(v1 *gin.RouterGroup) error {
    if err := requireAuthedDeps("@name@", m.Svc, m.Auth, m.RateLimit); err != nil {
        return err
    }
    h := NewUser@Name@Handler(m.Svc)
    g := v1.Group("/user", m.Auth, m.RateLimit).Group("/@plural@")
    g.GET("", h.List)
    g.GET("/cursor", h.ListByCursor)
    g.POST("", h.Create)
    g.GET("/:id", h.Get)
    g.PATCH("/:id", h.Update)
    g.DELETE("/:id", h.Delete)
    return nil
}
"""

OPENAPI_SCHEMAS_TEMPLATE = r"""    @Name@Item:
      type: object
      required: [id, title, done, created_at, updated_at]
      properties:
        id:
          type: string
        title:
          type: string
        done:
          type: boolean
        created_at:
          type: string
          example: "2026-06-05T10:00:00Z"
        updated_at:
          type: string
          example: "2026-06-05T10:00:00Z"

    @Name@CursorData:
      type: object
      required: [items, next_cursor]
      properties:
        items:
          type: array
          items:
            $ref: '#/components/schemas/@Name@Item'
        next_cursor:
          type: string
          description: 下一页游标，空串表示结束。请原样传回，不要从展示时间重建。

    @Name@ListData:
      type: object
      required: [items, page, page_size, total]
      properties:
        items:
          type: array
          items:
            $ref: '#/components/schemas/@Name@Item'
        page:
          type: integer
          format: int32
        page_size:
          type: integer
          format: int32
        total:
          type: integer
          format: int64

    Create@Name@Req:
      type: object
      required: [title]
      properties:
        title:
          type: string
          minLength: 1
          maxLength: 200

    Update@Name@Req:
      type: object
      description: |
        部分更新（PATCH）：只更新请求体中出现的字段，未出现的字段保持原值。
        两个字段都省略时返回参数校验错误。
      properties:
        title:
          type: string
          minLength: 1
          maxLength: 200
        done:
          type: boolean
          description: 显式传 false 会把 done 置为未完成；省略则保持原值
"""

OPENAPI_PATHS_TEMPLATE = r"""  /api/v1/user/@plural@:
    get:
      tags: [user]
      security:
        - bearerAuth: []
      parameters:
        - in: query
          name: page
          schema:
            type: integer
            minimum: 1
            maximum: 10000
            default: 1
        - in: query
          name: page_size
          schema:
            type: integer
            minimum: 1
            maximum: 100
            default: 20
      responses:
        '200':
          description: OK
          content:
            application/json:
              schema:
                allOf:
                  - $ref: '#/components/schemas/UnifiedResponse'
                  - type: object
                    properties:
                      data:
                        $ref: '#/components/schemas/@Name@ListData'
    post:
      tags: [user]
      security:
        - bearerAuth: []
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/Create@Name@Req'
      responses:
        '200':
          description: OK
          content:
            application/json:
              schema:
                allOf:
                  - $ref: '#/components/schemas/UnifiedResponse'
                  - type: object
                    properties:
                      data:
                        $ref: '#/components/schemas/@Name@Item'

  /api/v1/user/@plural@/cursor:
    get:
      tags: [user]
      summary: 按游标连续读取当前用户的 @plural@
      description: >-
        按 created_at DESC、id DESC 排序，不查询 total。首次省略 cursor，后续传入 next_cursor。
        游标仅适用于当前用户及当前模块，不保证快照一致性。不可混用 page 或 page_size。
      security:
        - bearerAuth: []
      parameters:
        - in: query
          name: cursor
          schema: {type: string, maxLength: 160}
        - in: query
          name: limit
          schema: {type: integer, minimum: 1, maximum: 100, default: 20}
      responses:
        '200':
          description: OK
          content:
            application/json:
              schema:
                allOf:
                  - $ref: '#/components/schemas/UnifiedResponse'
                  - type: object
                    properties:
                      data:
                        $ref: '#/components/schemas/@Name@CursorData'
        '400':
          description: 无效游标、查询范围不匹配、limit 非法或混用页码参数（code 20001）
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/UnifiedResponse'
        '401':
          description: 未登录
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/UnifiedResponse'

  /api/v1/user/@plural@/{id}:
    parameters:
      - in: path
        name: id
        required: true
        schema:
          type: string
    get:
      tags: [user]
      security:
        - bearerAuth: []
      responses:
        '200':
          description: OK
          content:
            application/json:
              schema:
                allOf:
                  - $ref: '#/components/schemas/UnifiedResponse'
                  - type: object
                    properties:
                      data:
                        $ref: '#/components/schemas/@Name@Item'
    patch:
      tags: [user]
      security:
        - bearerAuth: []
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/Update@Name@Req'
      responses:
        '200':
          description: OK
          content:
            application/json:
              schema:
                allOf:
                  - $ref: '#/components/schemas/UnifiedResponse'
                  - type: object
                    properties:
                      data:
                        $ref: '#/components/schemas/@Name@Item'
    delete:
      tags: [user]
      security:
        - bearerAuth: []
      responses:
        '200':
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/UnifiedResponse'
"""

OPENAPI_SCHEMA_CASES_TEMPLATE = r"""        {
            name:         "list @plural@",
            method:       http.MethodGet,
            template:     "/api/v1/user/@plural@",
            query:        "?page=1&page_size=20",
            queryParams:  []string{"page", "page_size"},
            headers:      authHeaders(repo.RoleUser),
            responseType: reflect.TypeOf(pagination.List[@name@service.Item]{}),
        },
        {
            name:         "cursor @plural@",
            method:       http.MethodGet,
            template:     "/api/v1/user/@plural@/cursor",
            query:        "?cursor=example&limit=20",
            queryParams:  []string{"cursor", "limit"},
            headers:      authHeaders(repo.RoleUser),
            responseType: reflect.TypeOf(pagination.CursorPage[@name@service.Item]{}),
        },
        {
            name:         "create @name@",
            method:       http.MethodPost,
            template:     "/api/v1/user/@plural@",
            headers:      authHeaders(repo.RoleUser),
            requestType:  reflect.TypeOf(create@Name@Req{}),
            payloads:     []map[string]any{{"title": "demo"}},
            responseType: reflect.TypeOf(@name@service.Item{}),
        },
        {
            name:         "get @name@",
            method:       http.MethodGet,
            template:     "/api/v1/user/@plural@/{id}",
            headers:      authHeaders(repo.RoleUser),
            responseType: reflect.TypeOf(@name@service.Item{}),
        },
        {
            name:         "update @name@",
            method:       http.MethodPatch,
            template:     "/api/v1/user/@plural@/{id}",
            headers:      authHeaders(repo.RoleUser),
            requestType:  reflect.TypeOf(update@Name@Req{}),
            payloads:     []map[string]any{{"title": "demo", "done": true}},
            responseType: reflect.TypeOf(@name@service.Item{}),
        },
        {
            name:     "delete @name@",
            method:   http.MethodDelete,
            template: "/api/v1/user/@plural@/{id}",
            headers:  authHeaders(repo.RoleUser),
            dataNull: true,
        },
"""

QUERY_CONSTRAINT_CASE_TEMPLATE = r"""        {
            key: "GET /api/v1/user/@plural@",
            params: pageQuerySpecs(),
        },
        {
            key: "GET /api/v1/user/@plural@/cursor",
            params: cursorQuerySpecs("limit"),
        },
"""

CONFORMANCE_TEMPLATE = r"""//go:build integration

package conformance

import (
    "context"
    "errors"
    "fmt"
    "testing"
    "time"

    "@module@/internal/repo"

    "github.com/google/uuid"
)

func mustCreate@Name@(t *testing.T, env Env, userID uuid.UUID, title string) *repo.@Name@ {
    t.Helper()
    item, err := env.Storage.@Plural@().Create(context.Background(), userID, title)
    if err != nil {
        t.Fatalf("create @name@ %q: %v", title, err)
    }
    return item
}

func mustGet@Name@(t *testing.T, env Env, id, userID uuid.UUID) *repo.@Name@ {
    t.Helper()
    item, err := env.Storage.@Plural@().GetByIDAndUserID(context.Background(), id, userID)
    if err != nil {
        t.Fatalf("get @name@ %v: %v", id, err)
    }
    return item
}

// test@Name@CreateAndGet 固定 Create 的返回契约：新行立即可读、done 默认 false、
// 时间戳由库填充（Create 没有调用方时间戳参数），随机 ID 查询映射 ErrNotFound。
func test@Name@CreateAndGet(t *testing.T, env Env) {
    ctx := context.Background()
    u := createUser(t, env, repo.RoleUser)
    start := time.Now()

    created := mustCreate@Name@(t, env, u.ID, "first @name@")
    if created.ID == uuid.Nil {
        t.Fatal("expected non-nil @name@ ID")
    }
    if created.UserID != u.ID || created.Title != "first @name@" || created.Done {
        t.Errorf("created @name@ mismatch: %+v", created)
    }
    if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
        t.Errorf("created timestamps not filled by DB: %+v", created)
    }
    if created.CreatedAt.Before(start.Add(-time.Minute)) || created.CreatedAt.After(time.Now().Add(time.Minute)) {
        t.Errorf("created_at = %v, want within one minute of %v", created.CreatedAt, start)
    }

    got := mustGet@Name@(t, env, created.ID, u.ID)
    if got.ID != created.ID || got.UserID != u.ID || got.Title != created.Title ||
        got.Done != created.Done || !got.CreatedAt.Equal(created.CreatedAt) || !got.UpdatedAt.Equal(created.UpdatedAt) {
        t.Errorf("GetByIDAndUserID = %+v, want %+v", got, created)
    }

    if _, err := env.Storage.@Plural@().GetByIDAndUserID(ctx, uuid.New(), u.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Get(random) error = %v, want ErrNotFound", err)
    }
}

// test@Name@Update 固定 PATCH 语义：只写非 nil 字段（另一字段保持原值），
// updated_at 前进而 created_at 不变；目标行不存在（随机 ID 或错误的 user_id）
// 一律映射 ErrNotFound。
func test@Name@Update(t *testing.T, env Env) {
    ctx := context.Background()
    u := createUser(t, env, repo.RoleUser)
    items := env.Storage.@Plural@()

    created := mustCreate@Name@(t, env, u.ID, "before")
    // 严格 After 依赖两引擎时间戳都是微秒精度，且 Create/Update 是独立语句；
    // 2ms 间隔用来消掉微秒并列。
    time.Sleep(2 * time.Millisecond)

    // 只更新 done：title 必须保持原值。
    done := true
    updated, err := items.Update(ctx, created.ID, u.ID, nil, &done)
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

    // 只更新 title：done 必须保持 true。
    title := "after"
    updated, err = items.Update(ctx, created.ID, u.ID, &title, nil)
    if err != nil {
        t.Fatalf("Update(title only): %v", err)
    }
    if updated.Title != "after" || !updated.Done {
        t.Errorf("title-only update reset done: %+v", updated)
    }

    // 两个字段都覆盖：显式 false 必须生效。
    no := false
    updated, err = items.Update(ctx, created.ID, u.ID, &title, &no)
    if err != nil {
        t.Fatalf("Update(both): %v", err)
    }
    if updated.Done {
        t.Errorf("explicit done=false was ignored: %+v", updated)
    }

    got := mustGet@Name@(t, env, created.ID, u.ID)
    if got.Title != "after" || got.Done {
        t.Errorf("Get after Update = %+v", got)
    }

    if _, err := items.Update(ctx, uuid.New(), u.ID, &title, &done); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Update(random) error = %v, want ErrNotFound", err)
    }
}

// test@Name@Delete 固定删除语义：删除后不可见，重复删除与随机 ID 删除都映射 ErrNotFound。
func test@Name@Delete(t *testing.T, env Env) {
    ctx := context.Background()
    u := createUser(t, env, repo.RoleUser)
    items := env.Storage.@Plural@()

    created := mustCreate@Name@(t, env, u.ID, "to delete")
    if err := items.Delete(ctx, created.ID, u.ID); err != nil {
        t.Fatalf("Delete: %v", err)
    }
    if _, err := items.GetByIDAndUserID(ctx, created.ID, u.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Get after Delete error = %v, want ErrNotFound", err)
    }
    if n, err := items.CountByUserID(ctx, u.ID); err != nil || n != 0 {
        t.Errorf("Count after Delete = %d, err = %v; want 0", n, err)
    }
    list, err := items.ListByUserIDPaginated(ctx, u.ID, 10, 0)
    if err != nil {
        t.Fatalf("List after Delete: %v", err)
    }
    if len(list) != 0 {
        t.Errorf("List after Delete len = %d, want 0", len(list))
    }
    if err := items.Delete(ctx, created.ID, u.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("second Delete error = %v, want ErrNotFound", err)
    }
    if err := items.Delete(ctx, uuid.New(), u.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Delete(random) error = %v, want ErrNotFound", err)
    }
}

// test@Name@CrossUserIsolation 固定租户边界：Get/Update/Delete 都带 user_id 条件，
// 拿他人 @name@ ID 操作一律 ErrNotFound，且不得改动原行。
func test@Name@CrossUserIsolation(t *testing.T, env Env) {
    ctx := context.Background()
    owner := createUser(t, env, repo.RoleUser)
    other := createUser(t, env, repo.RoleUser)
    items := env.Storage.@Plural@()

    owned := mustCreate@Name@(t, env, owner.ID, "owner @name@")
    otherItem := mustCreate@Name@(t, env, other.ID, "other @name@")

    list, err := items.ListByUserIDPaginated(ctx, owner.ID, 10, 0)
    if err != nil {
        t.Fatalf("List(owner): %v", err)
    }
    if len(list) != 1 || list[0].ID != owned.ID {
        t.Errorf("List(owner) = %+v, want only %v", list, owned.ID)
    }
    if n, err := items.CountByUserID(ctx, owner.ID); err != nil || n != 1 {
        t.Errorf("Count(owner) = %d, err = %v; want 1", n, err)
    }
    if n, err := items.CountByUserID(ctx, other.ID); err != nil || n != 1 {
        t.Errorf("Count(other) = %d, err = %v; want 1", n, err)
    }

    if _, err := items.GetByIDAndUserID(ctx, owned.ID, other.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Get(owner @name@ as other) error = %v, want ErrNotFound", err)
    }
    yes := true
    if _, err := items.Update(ctx, owned.ID, other.ID, nil, &yes); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Update(owner @name@ as other) error = %v, want ErrNotFound", err)
    }
    if err := items.Delete(ctx, owned.ID, other.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Delete(owner @name@ as other) error = %v, want ErrNotFound", err)
    }
    kept := mustGet@Name@(t, env, owned.ID, owner.ID)
    if kept.Title != "owner @name@" || kept.Done {
        t.Errorf("@name@ modified by cross-user update: %+v", kept)
    }

    if err := items.Delete(ctx, otherItem.ID, owner.ID); !errors.Is(err, repo.ErrNotFound) {
        t.Errorf("Delete(other @name@ as owner) error = %v, want ErrNotFound", err)
    }
    if got := mustGet@Name@(t, env, otherItem.ID, other.ID); got.ID != otherItem.ID {
        t.Errorf("other's @name@ missing after cross-user delete: %+v", got)
    }
}

// test@Name@PaginationOrder 验证并列的创建时间横跨页边界时仍按 ID 倒序，不重不漏。
func test@Name@PaginationOrder(t *testing.T, env Env) {
    ctx := context.Background()
    u := createUser(t, env, repo.RoleUser)
    items := env.Storage.@Plural@()

    const total = 4
    ids := make([]uuid.UUID, 0, total)
    for i := 0; i < total; i++ {
        item := mustCreate@Name@(t, env, u.ID, fmt.Sprintf("page-%d", i))
        ids = append(ids, item.ID)
    }
    // page-0 较新，其余三行同刻，跨越第 1、2 页。
    if _, err := env.DB.ExecContext(ctx, `UPDATE @plural@ SET created_at = '2020-01-01 00:00:00' WHERE title <> 'page-0'`); err != nil {
        t.Fatal(err)
    }

    if n, err := items.CountByUserID(ctx, u.ID); err != nil || n != total {
        t.Fatalf("Count = %d, err = %v; want %d", n, err, total)
    }

    page1, err := items.ListByUserIDPaginated(ctx, u.ID, 3, 0)
    if err != nil {
        t.Fatalf("page 1: %v", err)
    }
    page2, err := items.ListByUserIDPaginated(ctx, u.ID, 3, 3)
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

    empty, err := items.ListByUserIDPaginated(ctx, u.ID, 3, total)
    if err != nil {
        t.Fatalf("page past end: %v", err)
    }
    if len(empty) != 0 {
        t.Errorf("page past end len = %d, want 0", len(empty))
    }

    // 跨用户记录不能占用分页名额。删掉游标行并写入新记录后，应继续读取同刻的较小 ID。
    other := createUser(t, env, repo.RoleUser)
    mustCreate@Name@(t, env, other.ID, "other")
    first, err := items.ListByUserIDCursor(ctx, u.ID, nil, 3)
    if err != nil || len(first) != 3 || first[0].ID != ids[0] || first[1].ID != ids[1] || first[2].ID != ids[2] {
        t.Fatalf("first cursor page: %+v err=%v", first, err)
    }
    after := &repo.ListPosition{ID: first[2].ID, CreatedAt: first[2].CreatedAt}
    if err := items.Delete(ctx, after.ID, u.ID); err != nil {
        t.Fatal(err)
    }
    mustCreate@Name@(t, env, u.ID, "newer")
    last, err := items.ListByUserIDCursor(ctx, u.ID, after, 3)
    if err != nil || len(last) != 1 || last[0].ID != ids[3] {
        t.Fatalf("last cursor page: %+v err=%v", last, err)
    }
    after = &repo.ListPosition{ID: last[0].ID, CreatedAt: last[0].CreatedAt}
    end, err := items.ListByUserIDCursor(ctx, u.ID, after, 3)
    if err != nil || end == nil || len(end) != 0 {
        t.Fatalf("cursor past end: %+v err=%v", end, err)
    }
}
"""

CONFORMANCE_RUN_TEMPLATE = r"""// Run@Plural@ 执行 @Name@ 用例，只依赖 Storage 与 DB。
func Run@Plural@(t *testing.T, env Env) {
    t.Helper()
    requireBase(t, env)
    runCases(t, env, []suiteCase{
        {"@Name@CreateAndGet", test@Name@CreateAndGet},
        {"@Name@Update", test@Name@Update},
        {"@Name@Delete", test@Name@Delete},
        {"@Name@CrossUserIsolation", test@Name@CrossUserIsolation},
        {"@Name@PaginationOrder", test@Name@PaginationOrder},
    })
}
"""

E2E_TEMPLATE = r"""//go:build integration

package e2e_test

import (
    "encoding/json"
    "net/http"
    "testing"
)

func Test@Name@Lifecycle(t *testing.T) {
    login := registerAndLogin(t, uniquePhone(), "Str0ng!Pass")
    token := login.Tokens.AccessToken

    w, body := doJSON(t, http.MethodPost, "/api/v1/user/@plural@", map[string]any{
        "title": "e2e @name@",
    }, bearer(token)...)
    if w.Code != http.StatusOK || body.Code != 0 {
        t.Fatalf("create @name@: http=%d code=%d body=%s", w.Code, body.Code, w.Body.String())
    }

    var created struct {
        ID    string `json:"id"`
        Title string `json:"title"`
        Done  bool   `json:"done"`
    }
    if err := json.Unmarshal(body.Data, &created); err != nil {
        t.Fatalf("decode @name@: %v", err)
    }
    if created.Title != "e2e @name@" || created.Done {
        t.Fatalf("unexpected @name@: %+v", created)
    }

    w, body = doJSON(t, http.MethodGet, "/api/v1/user/@plural@?page=1&page_size=20", nil, bearer(token)...)
    if w.Code != http.StatusOK || body.Code != 0 {
        t.Fatalf("list @plural@: http=%d code=%d", w.Code, body.Code)
    }

    var list struct {
        Items []struct {
            ID string `json:"id"`
        } `json:"items"`
        Total int `json:"total"`
    }
    if err := json.Unmarshal(body.Data, &list); err != nil {
        t.Fatalf("decode list: %v", err)
    }
    if list.Total < 1 {
        t.Fatalf("expected at least 1 @name@, got %+v", list)
    }

    CheckOwnedCursor(t, "/api/v1/user/@plural@", token, created.ID)

    w, body = doJSON(t, http.MethodPatch, "/api/v1/user/@plural@/"+created.ID, map[string]any{
        "title": "updated",
        "done":  true,
    }, bearer(token)...)
    if w.Code != http.StatusOK || body.Code != 0 {
        t.Fatalf("update @name@: http=%d code=%d", w.Code, body.Code)
    }

    w, body = doJSON(t, http.MethodDelete, "/api/v1/user/@plural@/"+created.ID, nil, bearer(token)...)
    if w.Code != http.StatusOK || body.Code != 0 {
        t.Fatalf("delete @name@: http=%d code=%d", w.Code, body.Code)
    }
}
"""

PG_UP_TEMPLATE = r"""-- 模块 @name@：@plural@（make new-module 生成，按领域需要调整）。
CREATE TABLE @plural@ (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title      VARCHAR(200) NOT NULL,
    done       BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_@plural@_cursor ON @plural@(user_id, created_at DESC, id DESC);
"""

MYSQL_UP_TEMPLATE = r"""-- 模块 @name@：@plural@（make new-module 生成，按领域需要调整）。
CREATE TABLE @plural@ (
    id         CHAR(36) NOT NULL PRIMARY KEY,
    user_id    CHAR(36) NOT NULL,
    title      VARCHAR(200) NOT NULL,
    done       BOOLEAN NOT NULL DEFAULT FALSE,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    INDEX idx_@plural@_cursor (user_id, created_at DESC, id DESC),
    CONSTRAINT fk_@plural@_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
"""

DOWN_TEMPLATE = r"""DROP TABLE IF EXISTS @plural@;
"""

PG_SCHEMA_TEMPLATE = r"""-- Create "@plural@" table
CREATE TABLE "public"."@plural@" (
  "id" uuid NOT NULL DEFAULT gen_random_uuid(),
  "user_id" uuid NOT NULL,
  "title" character varying(200) NOT NULL,
  "done" boolean NOT NULL DEFAULT false,
  "created_at" timestamptz NOT NULL DEFAULT now(),
  "updated_at" timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY ("id"),
  CONSTRAINT "@plural@_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE
);
-- Create index "idx_@plural@_cursor" to table: "@plural@"
CREATE INDEX "idx_@plural@_cursor" ON "public"."@plural@" ("user_id", "created_at" DESC, "id" DESC);
"""

MYSQL_SCHEMA_TEMPLATE = r"""-- Create "@plural@" table
CREATE TABLE `@plural@` (
  `id` char(36) NOT NULL,
  `user_id` char(36) NOT NULL,
  `title` varchar(200) NOT NULL,
  `done` bool NOT NULL DEFAULT 0,
  `created_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `updated_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  PRIMARY KEY (`id`),
  INDEX `idx_@plural@_cursor` (`user_id`, `created_at` DESC, `id` DESC),
  CONSTRAINT `fk_@plural@_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON UPDATE NO ACTION ON DELETE CASCADE
) CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
"""


def main():
    if len(sys.argv) != 3:
        die("用法: scripts/new_module.py <repo-root> <name>")
    root = Path(sys.argv[1]).resolve()
    raw_name = sys.argv[2]

    if not NAME_RE.match(raw_name):
        die(
            "NAME=%r 非法：须为单个小写字母开头的字母数字单词（^[a-z][a-z0-9]*$），"
            "例如 order / invoice / category。" % raw_name
        )
    if raw_name in RESERVED:
        die("NAME=%r 与内置模块重名（保留名：%s）" % (raw_name, ", ".join(sorted(RESERVED))))
    if raw_name in GO_KEYWORDS:
        die("NAME=%r 是 Go 关键字，生成的字段名/包名不合法；请换一个模块名" % raw_name)

    name = raw_name
    Name = pascal(name)
    plural = pluralize(name)
    Plural = pascal(plural)
    tokens = {
        "name": name,
        "Name": Name,
        "plural": plural,
        "Plural": Plural,
        "alias": name[0],
    }

    backend = root / "backend"
    gomod_path = backend / "go.mod"
    gomod = gomod_path.read_text(encoding="utf-8") if gomod_path.is_file() else ""
    m = re.search(r"(?m)^module\s+(\S+)\s*$", gomod)
    if not m:
        die("%s 缺少 module 声明" % rel(root, gomod_path))
    module_path = m.group(1)
    tokens["module"] = module_path

    def read(rel_path):
        p = root / rel_path
        if not p.is_file():
            die("缺少必要文件 %s；请在仓库根目录运行" % rel_path)
        return p.read_text(encoding="utf-8")

    def render_tpl(template, extra=None):
        merged = dict(tokens)
        if extra:
            merged.update(extra)
        return render(template, merged)

    # ── 冲突预检 ─────────────────────────────────────────────────────────────
    existing_tables = set()
    for schema_rel in ("backend/schema/postgres.sql", "backend/schema/mysql.sql"):
        existing_tables |= table_names(read(schema_rel))
    for mig_dir_rel in ("backend/migrations", "backend/migrations/mysql"):
        mig_dir = root / mig_dir_rel
        if not mig_dir.is_dir():
            die("缺少迁移目录 %s" % mig_dir_rel)
        for p in mig_dir.iterdir():
            if p.is_file() and p.suffix == ".sql":
                existing_tables |= table_names(p.read_text(encoding="utf-8"))
    if plural in existing_tables:
        die("表名 %s 已存在（由 NAME=%s 推导）；请换一个模块名" % (plural, name))
    if name in existing_tables:
        die(
            "NAME=%r 与现有表名 %s 相同：表 %s 已存在，多半是把模块名写成了复数；"
            "请用单数名（如 order 而非 orders）" % (name, name, name)
        )

    service_dir = backend / "internal/service" / name
    if service_dir.exists():
        die("目录 %s 已存在；模块 %s 可能已生成过" % (rel(root, service_dir), name))

    pg_dir = backend / "migrations"
    mysql_dir = backend / "migrations/mysql"
    pg_num = max_migration_number(pg_dir, "backend/migrations") + 1
    mysql_num = max_migration_number(mysql_dir, "backend/migrations/mysql") + 1
    pg_files = [
        (pg_dir / ("%06d_%s.up.sql" % (pg_num, plural)), render_tpl(PG_UP_TEMPLATE)),
        (pg_dir / ("%06d_%s.down.sql" % (pg_num, plural)), render_tpl(DOWN_TEMPLATE)),
    ]
    mysql_files = [
        (mysql_dir / ("%06d_%s.up.sql" % (mysql_num, plural)), render_tpl(MYSQL_UP_TEMPLATE)),
        (mysql_dir / ("%06d_%s.down.sql" % (mysql_num, plural)), render_tpl(DOWN_TEMPLATE)),
    ]

    new_files = [
        (backend / "internal/repo" / (name + "_repo.go"), render_tpl(REPO_IFACE_TEMPLATE)),
        (backend / "internal/repo/bunstore" / (name + "_repo.go"), render_tpl(BUN_REPO_TEMPLATE)),
        (backend / "internal/repo/bunstore" / (name + "_repo_test.go"), render_tpl(BUN_LIST_TEST_TEMPLATE)),
        (service_dir / "service.go", render_tpl(SERVICE_TEMPLATE)),
        (service_dir / "service_test.go", render_tpl(SERVICE_TEST_TEMPLATE)),
        (backend / "internal/http" / ("user_" + name + ".go"), render_tpl(HANDLER_TEMPLATE)),
        (backend / "internal/http" / ("user_" + name + "_test.go"), render_tpl(HANDLER_TEST_TEMPLATE)),
        (backend / "internal/repo/conformance" / (plural + ".go"), render_tpl(CONFORMANCE_TEMPLATE)),
        (backend / "e2e" / (name + "_test.go"), render_tpl(E2E_TEMPLATE)),
    ] + pg_files + mysql_files

    for path, _ in new_files:
        if path.exists():
            die("目标文件已存在: %s" % rel(root, path))

    # ── 先读取所有待补丁文件 ─────────────────────────────────────────────────
    files_to_patch = [
        "backend/internal/repo/types.go",
        "backend/internal/repo/store.go",
        "backend/internal/repo/constraints_test.go",
        "backend/internal/repo/bunstore/models.go",
        "backend/internal/repo/bunstore/store.go",
        "backend/internal/http/module.go",
        "backend/internal/http/fakes_test.go",
        "backend/internal/http/router_test.go",
        "backend/internal/http/openapi_schema_test.go",
        "backend/internal/app/app.go",
        "backend/internal/repo/conformance/env.go",
        "backend/internal/repo/conformance/pgharness/conformance_test.go",
        "backend/internal/repo/conformance/mysqlharness/conformance_test.go",
        "backend/schema/postgres.sql",
        "backend/schema/mysql.sql",
        "docs/api/openapi.yaml",
    ]
    patched = {p: read(p) for p in files_to_patch}

    def insert_at_marker(rel_path, key, block):
        # 支持多行 Go / YAML，按标记所在层级缩进。只在内存中修改，所有预检成功后才写入。
        prefix = "#" if rel_path.endswith(".yaml") else "//"
        marker = f"{prefix} scaffold:{key}"
        text = patched[rel_path]
        matches = list(re.finditer(r"(?m)^([ \t]*)" + re.escape(marker) + r"[ \t]*$", text))
        if len(matches) != 1:
            die("%s: %s 匹配 %d 次（期望 1 次），请检查生成标记" % (rel_path, marker, len(matches)))
        match = matches[0]
        content = textwrap.indent(textwrap.dedent(block).rstrip(), match[1])
        separator = "\n\n" if not match[1] or prefix == "#" else "\n"
        patched[rel_path] = text[:match.start()] + content + separator + text[match.start():]

    module_rel = "backend/internal/http/module.go"
    app_rel = "backend/internal/app/app.go"
    storage_rel = "backend/internal/repo/store.go"
    fakes_rel = "backend/internal/http/fakes_test.go"
    schema_test_rel = "backend/internal/http/openapi_schema_test.go"
    router_rel = "backend/internal/http/router_test.go"
    if re.search(r"\b" + re.escape(Name) + r"Module\b", patched[module_rel]):
        die("%s 已存在 %sModule" % (module_rel, Name))
    if (name + "Svc :=") in patched[app_rel]:
        die("%s 已存在 %sSvc" % (app_rel, name))
    if re.search(r"\b" + re.escape(Plural) + r"\(\)", patched[storage_rel]):
        die("%s 已存在方法 %s()" % (storage_rel, Plural))
    service_import = f'"{module_path}/internal/service/{name}"'
    for target in (module_rel, app_rel, fakes_rel, schema_test_rel):
        if service_import in patched[target]:
            die(f"{target}: import 已存在: {service_import}")
        insert_at_marker(target, "service-imports", f"{name}service {service_import}")

    # 下游移除两个示例列表后，原测试文件也可能已经没有分页包导入。
    pagination_import = f'"{module_path}/pkg/pagination"'
    for target in (fakes_rel, schema_test_rel):
        if pagination_import not in patched[target]:
            insert_at_marker(target, "service-imports", pagination_import)

    insert_at_marker(module_rel, "module-types", render_tpl(MODULE_BLOCK_TEMPLATE))
    insert_at_marker(
        app_rel, "services",
        f"{name}Svc := {name}service.New(storage.{Plural}(), {name}service.WithLogger(logger))",
    )
    insert_at_marker(
        app_rel, "modules",
        f"internalhttp.{Name}Module{{Svc: {name}Svc, Auth: authMiddleware, RateLimit: userRateLimit}},",
    )
    insert_at_marker(storage_rel, "repositories", f"{Plural}() {Name}Repo")
    frozen_rel = "backend/internal/repo/constraints_test.go"
    if f'"{Plural}"' in patched[frozen_rel]:
        die(f"{frozen_rel}: 冻结方法集已包含 {Plural}")
    insert_at_marker(frozen_rel, "storage-methods", f'"{Plural}",')

    # repo/types.go 实体
    types_rel = "backend/internal/repo/types.go"
    patched[types_rel] = (
        patched[types_rel].rstrip("\n") + "\n\n" + render_tpl(REPO_TYPE_TEMPLATE).rstrip("\n") + "\n"
    )

    # bunstore/models.go 模型
    models_rel = "backend/internal/repo/bunstore/models.go"
    patched[models_rel] = (
        patched[models_rel].rstrip("\n") + "\n\n" + render_tpl(MODEL_TEMPLATE).rstrip("\n") + "\n"
    )

    # bunstore/store.go 访问器
    bun_store_rel = "backend/internal/repo/bunstore/store.go"
    insert_at_marker(bun_store_rel, "repo-accessors", render_tpl("""\
        func (s *Store) @Plural@() repo.@Name@Repo {
            return &@name@Repo{idb: s.idb, d: s.d}
        }
    """))

    insert_at_marker(router_rel, "test-fields", f"{name} *fake{Name}Service")
    insert_at_marker(router_rel, "test-services", f"{name}: &fake{Name}Service{{}},")
    insert_at_marker(
        fakes_rel, "test-modules",
        f"{Name}Module{{Svc: ts.{name}, Auth: auth, RateLimit: rateLimit}},",
    )
    patched[fakes_rel] = (
        patched[fakes_rel].rstrip("\n") + "\n" + render_tpl(FAKE_TEMPLATE).rstrip("\n") + "\n"
    )

    insert_at_marker(schema_test_rel, "schema-cases", render_tpl(OPENAPI_SCHEMA_CASES_TEMPLATE))
    insert_at_marker(schema_test_rel, "query-cases", render_tpl(QUERY_CONSTRAINT_CASE_TEMPLATE))

    env_rel = "backend/internal/repo/conformance/env.go"
    if re.search(r"\bRun" + re.escape(Plural) + r"\(", patched[env_rel]):
        die("%s 已存在 Run%s" % (env_rel, Plural))
    insert_at_marker(env_rel, "conformance-reset", f"`DELETE FROM {plural}`,")
    insert_at_marker(env_rel, "conformance-suites", render_tpl(CONFORMANCE_RUN_TEMPLATE))
    for harness_rel in (
        "backend/internal/repo/conformance/pgharness/conformance_test.go",
        "backend/internal/repo/conformance/mysqlharness/conformance_test.go",
    ):
        insert_at_marker(harness_rel, "conformance", f"conformance.Run{Plural}(t, env)")

    # 声明式 schema 追加
    for schema_rel, template in (
        ("backend/schema/postgres.sql", PG_SCHEMA_TEMPLATE),
        ("backend/schema/mysql.sql", MYSQL_SCHEMA_TEMPLATE),
    ):
        patched[schema_rel] = (
            patched[schema_rel].rstrip("\n") + "\n" + render_tpl(template).rstrip("\n") + "\n"
        )

    # OpenAPI 文档：components.schemas 追加 + paths 追加
    openapi_rel = "docs/api/openapi.yaml"
    if ("  /api/v1/user/" + plural + ":") in patched[openapi_rel]:
        die("%s 已存在路径 /api/v1/user/%s" % (openapi_rel, plural))
    if ("    " + Name + "Item:") in patched[openapi_rel]:
        die("%s 已存在 schema %sItem" % (openapi_rel, Name))
    insert_at_marker(openapi_rel, "schemas", render_tpl(OPENAPI_SCHEMAS_TEMPLATE))
    insert_at_marker(openapi_rel, "paths", render_tpl(OPENAPI_PATHS_TEMPLATE))

    # ── 落盘 ─────────────────────────────────────────────────────────────────
    for path, content in new_files:
        path.parent.mkdir(parents=True, exist_ok=True)
        try:
            with path.open("x", encoding="utf-8") as f:
                f.write(content)
        except OSError as e:
            die("写入 %s 失败: %s" % (rel(root, path), e))
    for rel_path, content in patched.items():
        p = root / rel_path
        p.write_text(content, encoding="utf-8")

    touched_go = [
        "backend/internal/repo/" + name + "_repo.go",
        "backend/internal/repo/bunstore/" + name + "_repo.go",
        "backend/internal/repo/bunstore/" + name + "_repo_test.go",
        "backend/internal/service/" + name + "/service.go",
        "backend/internal/service/" + name + "/service_test.go",
        "backend/internal/http/user_" + name + ".go",
        "backend/internal/http/user_" + name + "_test.go",
        "backend/internal/repo/conformance/" + plural + ".go",
        "backend/e2e/" + name + "_test.go",
        "backend/internal/repo/types.go",
        "backend/internal/repo/store.go",
        "backend/internal/repo/constraints_test.go",
        "backend/internal/repo/bunstore/models.go",
        "backend/internal/repo/bunstore/store.go",
        "backend/internal/http/module.go",
        "backend/internal/http/fakes_test.go",
        "backend/internal/http/router_test.go",
        "backend/internal/http/openapi_schema_test.go",
        "backend/internal/app/app.go",
        "backend/internal/repo/conformance/env.go",
        "backend/internal/repo/conformance/pgharness/conformance_test.go",
        "backend/internal/repo/conformance/mysqlharness/conformance_test.go",
    ]

    def run_cmd(args, cwd, desc):
        print("[verify] %s: %s" % (desc, " ".join(args)))
        proc = subprocess.run(args, cwd=str(cwd))
        if proc.returncode != 0:
            die(
                "%s 失败（exit %d）。生成结果已保留在磁盘；"
                "请检查上述输出，修复后清理本次生成/改动再重试。" % (desc, proc.returncode)
            )

    run_cmd(["gofmt", "-w"] + touched_go, root, "gofmt")
    run_cmd(["go", "build", "./..."], backend, "go build")
    run_cmd(
        [
            "go",
            "test",
            "./internal/repo",
            "./internal/repo/bunstore",
            "./internal/service/" + name,
            "./internal/http",
            "./migrations",
        ],
        backend,
        "go test（目标包）",
    )
    run_cmd(
        [
            "go",
            "vet",
            "-tags=integration",
            "./internal/repo/conformance/...",
            "./e2e/...",
        ],
        backend,
        "go vet -tags=integration",
    )

    print("OK: 模块 %s 已生成并通过自检（gofmt / go build / 目标包 go test / integration tag go vet）。" % name)
    print("  migrations: %s, %s" % (rel(root, pg_files[0][0]), rel(root, mysql_files[0][0])))
    print("  repo/service/http: internal/{repo,service/%s,http} + bunstore + schema + openapi" % name)
    print("  tests: 仓储 SQL、service、handler、conformance、E2E 已生成并接线（含页码和游标列表）；")
    print("         其中 conformance/E2E 需要数据库，已通过 go vet 编译但未在自检中执行。")
    print("下一步：")
    print("  1. 按领域调整字段/校验/文案（模板当前沿用 title/done 结构），同步 OpenAPI 与测试；")
    print("  2. 本地有数据库时执行 make migrate-up（PG 与 DB_DRIVER=mysql 各一次）与 make schema-drift；")
    print("  3. 提交前运行 make lint（含 integration tag）与 make test-integration / make test-e2e；")
    print("  4. 合并后确认 CI 的 Migrations job 中 drift 步骤通过——自检不含 Atlas 回放，")
    print("     迁移与声明的一致性最终以真实库为准。")


if __name__ == "__main__":
    main()
