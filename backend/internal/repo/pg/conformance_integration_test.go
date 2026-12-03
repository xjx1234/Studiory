//go:build integration

package pg

import (
	"context"
	"fmt"
	"testing"

	"backend/internal/repo/conformance"

	"github.com/google/uuid"
)

// TestRepoConformance 在当前 PostgreSQL 容器上跑共享套件；bun 实现接入后
// 在同一父测试下增加 bun subtest，复用同一个数据库。
func TestRepoConformance(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		conformance.Run(t, conformance.Env{
			Storage:            testStore,
			DB:                 testDB,
			BlockUsers:         blockConformanceUsers,
			WaitForLockWaiters: pollLockWaiters,
		})
	})
	t.Run("bun", func(t *testing.T) {
		conformance.Run(t, conformance.Env{
			Storage:            testBunStore,
			DB:                 testDB,
			BlockUsers:         blockConformanceUsers,
			WaitForLockWaiters: pollLockWaiters,
		})
	})
}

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
