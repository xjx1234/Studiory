//go:build integration

package mysql

import (
	"context"
	"fmt"
	"testing"

	"backend/internal/repo/conformance"

	"github.com/google/uuid"
)

// TestRepoConformance 在当前 MySQL 容器上跑共享套件；Step 4 接入 bun 后
// 在同一父测试下增加 bun subtest，复用同一个数据库。
func TestRepoConformance(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		env := conformance.Env{
			Storage:            testStorage,
			DB:                 testDB,
			BlockUsers:         blockConformanceUsers,
			WaitForLockWaiters: pollLockWaiters,
			ColumnText:         mysqlColumnText,
		}
		conformance.RunUsers(t, env)
		conformance.RunTodos(t, env)
		conformance.RunAudit(t, env)
	})
}

func mysqlColumnText(column string) string { return "CAST(" + column + " AS CHAR)" }

func blockConformanceUsers(ctx context.Context, ids ...uuid.UUID) (func() error, error) {
	if len(ids) != 2 {
		return nil, fmt.Errorf("block users: want 2 ids, got %d", len(ids))
	}
	tx, err := testDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM users WHERE id IN (?, ?) ORDER BY id FOR UPDATE`,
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
