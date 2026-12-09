//go:build integration

package pgharness_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type upsertProbeUser struct {
	bun.BaseModel `bun:"table:users,alias:u"`

	ID       uuid.UUID `bun:"id,pk"`
	Phone    *string   `bun:"phone"`
	Nickname string    `bun:"nickname"`
	Role     string    `bun:"role"`
}

// TestBunUpsertOnConflict 是 ADR 0001 要求的 test-only 探针：验证 bun 的
// PostgreSQL ON CONFLICT 写法可用，不进入 repo.UserRepo 契约。
func TestBunUpsertOnConflict(t *testing.T) {
	ctx := context.Background()
	phone := uniquePhone()
	t.Cleanup(func() {
		if _, err := testDB.ExecContext(context.Background(),
			`DELETE FROM users WHERE phone = $1`, phone); err != nil {
			t.Errorf("cleanup upsert probe: %v", err)
		}
	})

	first := &upsertProbeUser{Phone: &phone, Nickname: "first", Role: repo.RoleUser}
	if err := testBunDB.NewInsert().
		Model(first).
		Column("phone", "nickname", "role").
		On("CONFLICT (phone) DO UPDATE SET nickname = EXCLUDED.nickname").
		Returning("id, nickname").
		Scan(ctx); err != nil {
		t.Fatalf("insert first: %v", err)
	}
	if first.ID == uuid.Nil {
		t.Fatal("first insert did not return id")
	}

	second := &upsertProbeUser{Phone: &phone, Nickname: "second", Role: repo.RoleUser}
	if err := testBunDB.NewInsert().
		Model(second).
		Column("phone", "nickname", "role").
		On("CONFLICT (phone) DO UPDATE SET nickname = EXCLUDED.nickname").
		Returning("id, nickname").
		Scan(ctx); err != nil {
		t.Fatalf("upsert second: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("upsert id = %v, want existing %v", second.ID, first.ID)
	}
	if second.Nickname != "second" {
		t.Errorf("upsert nickname = %q, want second", second.Nickname)
	}

	var count int
	if err := testDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE phone = $1`, phone).Scan(&count); err != nil {
		t.Fatalf("count upsert rows: %v", err)
	}
	if count != 1 {
		t.Errorf("upsert rows = %d, want 1", count)
	}
}

func uniquePhone() string {
	id := uuid.New()
	return fmt.Sprintf("137%08d", binary.BigEndian.Uint32(id[:4])%100000000)
}
