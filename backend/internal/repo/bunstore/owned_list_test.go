package bunstore

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// 生成模块复用这组 SQL 断言，不依赖保留 Todo 示例。
type ownedListRepo[T any] interface {
	ListByUserIDCursor(context.Context, uuid.UUID, *repo.ListPosition, int32) ([]T, error)
	ListByUserIDPaginated(context.Context, uuid.UUID, int32, int32) ([]T, error)
}

// CheckOwnedListSQL 是生成模块使用的测试入口。仅在 _test.go 导出，移除所有示例后仍可复用。
func CheckOwnedListSQL[T any](t *testing.T, s *Store, r *recorder, items ownedListRepo[T]) {
	t.Helper()
	ctx := t.Context()
	guard := "WHERE (user_id = '" + otherID.String() + "')"
	order := " ORDER BY created_at DESC, id DESC LIMIT 21"
	if _, err := items.ListByUserIDPaginated(ctx, otherID, 21, 42); err != nil {
		t.Fatal(err)
	}
	requireSQL(t, withoutIdentQuotes(r.take(t, 1)[0]), guard+order+" OFFSET 42")
	if _, err := items.ListByUserIDCursor(ctx, otherID, nil, 0); err != nil {
		t.Fatal(err)
	}
	r.take(t, 0)
	rows, err := items.ListByUserIDCursor(ctx, otherID, nil, 21)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("first page: %v %v", rows, err)
	}
	first := withoutIdentQuotes(r.take(t, 1)[0])
	if !strings.HasSuffix(first, guard+order) {
		t.Fatalf("first page: %s", first)
	}

	after := &repo.ListPosition{CreatedAt: fixtureTime, ID: fixtureID}
	r.row = &singleRow{columns: []string{"id", "user_id"}, values: []driver.Value{fixtureID.String(), otherID.String()}}
	rows, err = items.ListByUserIDCursor(ctx, otherID, after, 21)
	if err != nil || len(rows) != 1 {
		t.Fatalf("next page: %v %v", rows, err)
	}
	query := withoutIdentQuotes(r.take(t, 1)[0])
	if !strings.HasSuffix(query, guard+" AND "+expectedCursorBound(s)+order) {
		t.Fatalf("next page: %s", query)
	}
	r.err = errors.New("read failed")
	if _, err := items.ListByUserIDCursor(ctx, otherID, after, 21); err != r.err {
		t.Fatalf("lost read error: %v", err)
	}
}

func expectedCursorBound(s *Store) string {
	bound := "((created_at, id) < ('2026-12-01 02:00:00.123456+00:00', '" + fixtureID.String() + "'))"
	if _, ok := s.d.(mysqlDialect); ok {
		bound = "((created_at < '2026-12-01 02:00:00.123456' OR (created_at = '2026-12-01 02:00:00.123456' AND id < '" + fixtureID.String() + "')))"
	}
	return bound
}
