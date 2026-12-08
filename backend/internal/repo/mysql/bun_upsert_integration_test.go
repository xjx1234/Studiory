//go:build integration

package mysql

import (
	"context"
	"testing"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/mysqldialect"
)

type upsertProbeUser struct {
	bun.BaseModel `bun:"table:users,alias:u"`

	ID       string  `bun:"id,pk"`
	Phone    *string `bun:"phone"`
	Nickname string  `bun:"nickname"`
	Role     string  `bun:"role"`
}

// TestBunUpsertOnDuplicateKey 是 ADR 0001 要求的 MySQL test-only 探针：
// 验证 bun 的 ON DUPLICATE KEY UPDATE 写法可用，不进入 repo.UserRepo 契约。
func TestBunUpsertOnDuplicateKey(t *testing.T) {
	ctx := context.Background()
	phone := uniquePhone()
	t.Cleanup(func() {
		if _, err := testDB.ExecContext(context.Background(),
			`DELETE FROM users WHERE phone = ?`, phone); err != nil {
			t.Errorf("cleanup upsert probe: %v", err)
		}
	})

	db := bun.NewDB(testDB, mysqldialect.New())
	first := &upsertProbeUser{
		ID:       uuid.NewString(),
		Phone:    &phone,
		Nickname: "first",
		Role:     repo.RoleUser,
	}
	if _, err := db.NewInsert().
		Model(first).
		Column("id", "phone", "nickname", "role").
		On("DUPLICATE KEY UPDATE nickname = VALUES(nickname)").
		Exec(ctx); err != nil {
		t.Fatalf("insert first: %v", err)
	}

	second := &upsertProbeUser{
		ID:       uuid.NewString(),
		Phone:    &phone,
		Nickname: "second",
		Role:     repo.RoleUser,
	}
	if _, err := db.NewInsert().
		Model(second).
		Column("id", "phone", "nickname", "role").
		On("DUPLICATE KEY UPDATE nickname = VALUES(nickname)").
		Exec(ctx); err != nil {
		t.Fatalf("upsert second: %v", err)
	}

	got, err := testStorage.Users().GetByPhone(ctx, phone)
	if err != nil {
		t.Fatalf("GetByPhone after upsert: %v", err)
	}
	if got.ID != uuid.MustParse(first.ID) {
		t.Errorf("upsert id = %v, want existing %v", got.ID, first.ID)
	}
	if got.Nickname != "second" {
		t.Errorf("upsert nickname = %q, want second", got.Nickname)
	}

	var count int
	if err := testDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE phone = ?`, phone).Scan(&count); err != nil {
		t.Fatalf("count upsert rows: %v", err)
	}
	if count != 1 {
		t.Errorf("upsert rows = %d, want 1", count)
	}
}
