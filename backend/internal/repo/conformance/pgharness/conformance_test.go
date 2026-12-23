//go:build integration

package pgharness_test

import (
	"testing"

	"backend/internal/repo"
	"backend/internal/repo/conformance"
)

// TestRepoConformance 在当前 PostgreSQL 容器上运行共享 conformance 套件；
// 全部仓储走 bun 实现（bunstore.NewBorrowed）。
func TestRepoConformance(t *testing.T) {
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
	// scaffold:conformance
	conformance.RunAudit(t, env)
	conformance.RunUserAuditTx(t, env)
	conformance.RunUserRevocationTx(t, env)
}
