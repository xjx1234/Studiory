//go:build integration

package mysqlharness_test

import (
	"context"
	"testing"

	"backend/internal/repo"
	"backend/internal/repo/conformance"
)

// TestRepoConformance 在同一 MySQL 库上对 legacy 与 bun 双跑共享套件。
// 两侧共享 testDB：legacy 拥有并负责关闭，bun 经 NewBorrowed 借用。
func TestRepoConformance(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		runConformance(t, testLegacy)
	})

	t.Run("bun", func(t *testing.T) {
		runConformance(t, testBun)

		// 借用方 Close 不得关闭共享句柄（ADR 0002 决策 5 / T3-3 验收）。
		testBun.Close()
		if err := testDB.PingContext(context.Background()); err != nil {
			t.Fatalf("borrowed Close must not close the shared handle: %v", err)
		}
	})
}

func runConformance(t *testing.T, storage repo.Storage) {
	t.Helper()
	env := conformance.Env{
		Storage:            storage,
		DB:                 testDB,
		BlockUsers:         blockConformanceUsers,
		WaitForLockWaiters: pollLockWaiters,
		ColumnText:         mysqlColumnText,
	}
	conformance.RunUsers(t, env)
	conformance.RunTodos(t, env)
	conformance.RunAudit(t, env)
}
