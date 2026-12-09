//go:build integration

package pgharness_test

import (
	"testing"

	"backend/internal/repo"
	"backend/internal/repo/conformance"
)

// TestRepoConformance 在当前 PostgreSQL 容器上让 legacy 与 bun 共享同一数据库双跑。
// bun 侧 users/OAuth/tx/Audit/Todos 均为真实实现（T2-1/T2-2 起不再委托 legacy）。
// 删除 repo/pg 时移除 legacy 子测试，本入口常驻。
func TestRepoConformance(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		runConformance(t, testStore)
	})
	t.Run("bun", func(t *testing.T) {
		runConformance(t, testBunStore)
	})
}

func runConformance(t *testing.T, storage repo.Storage) {
	t.Helper()
	env := conformance.Env{
		Storage:            storage,
		DB:                 testDB,
		BlockUsers:         blockConformanceUsers,
		WaitForLockWaiters: pollLockWaiters,
		ColumnText:         pgColumnText,
	}
	conformance.RunUsers(t, env)
	conformance.RunTodos(t, env)
	conformance.RunAudit(t, env)
}
