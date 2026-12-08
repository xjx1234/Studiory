//go:build integration

package pg

import (
	"context"
	"fmt"
	"testing"

	"backend/internal/repo/conformance"

	"github.com/google/uuid"
)

// TestRepoConformance 在当前 PostgreSQL 容器上让 legacy 与 bun 共享同一数据库双跑。
// 过渡期 bun 的 Todos/Audit 仍委托 legacy，因此 Audit 用例在 bun subtest 通过
// 不代表 bun audit 已有实现——要到 T2-1 之后才覆盖 bun。
func TestRepoConformance(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		conformance.Run(t, conformance.Env{
			Storage:            testStore,
			DB:                 testDB,
			BlockUsers:         blockConformanceUsers,
			WaitForLockWaiters: pollLockWaiters,
			ColumnText:         pgColumnText,
		})
	})
	t.Run("bun", func(t *testing.T) {
		conformance.Run(t, conformance.Env{
			Storage:            testBunStore,
			DB:                 testDB,
			BlockUsers:         blockConformanceUsers,
			WaitForLockWaiters: pollLockWaiters,
			ColumnText:         pgColumnText,
		})
	})
}

func pgColumnText(column string) string { return column + "::text" }

func blockConformanceUsers(ctx context.Context, ids ...uuid.UUID) (func() error, error) {
	if len(ids) != 2 {
		return nil, fmt.Errorf("block users: want 2 ids, got %d", len(ids))
	}
	tx, err := testDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id::text FROM users WHERE id::text IN ($1, $2) ORDER BY id FOR UPDATE`,
		ids[0].String(), ids[1].String())
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = tx.Rollback()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx.Rollback, nil
}
