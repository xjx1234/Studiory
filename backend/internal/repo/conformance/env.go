//go:build integration

// Package conformance 提供与具体实现无关的 repo.Storage 集成测试套件。
//
// 同一组断言分别跑在 PG（legacy + bun）与 MySQL（legacy）上；过渡期 bun 的
// Todos/Audit 仍委托 legacy。套件只验证 repo.Storage 承诺的行为；排序规则、
// 时间戳表示、CHECK 约束、pgx/pgxpool 与 performance_schema 探测等引擎细节
// 仍留在各驱动包和 internal/dbparity。
package conformance

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// Env 提供一个被测实现及并发用例所需的夹具。DB 必须与 Storage 指向同一数据库。
type Env struct {
	Storage repo.Storage
	DB      *sql.DB

	// BlockUsers 在独立事务中锁住给定用户行，返回释放函数。套件用它把两个守卫
	// 事务卡在“已读快照、尚未写入”的位置。
	BlockUsers func(ctx context.Context, ids ...uuid.UUID) (release func() error, err error)

	// WaitForLockWaiters 在至少 want 个会话等待行锁后返回。必须轮询引擎自己的
	// 等待来源；固定 sleep 会与查询规划、连接建立产生竞态。
	WaitForLockWaiters func(ctx context.Context, want int) error

	// ColumnText 把列按文本投影：PG 用 `col::text`，MySQL 用 `CAST(col AS CHAR)`。
	// 套件用它读回 uuid 与 JSON 列，不依赖各驱动对这两类值的 Scan 行为。
	// column 仅限套件内部固定列名，不得传入外部输入（该值会拼进 SQL）。
	ColumnText func(column string) string
}

// Run 执行共享套件（Users/OAuth/Todos/Audit）。每个 subtest 都从空业务表开始，不依赖用例顺序或残留数据。
func Run(t *testing.T, env Env) {
	t.Helper()
	if env.Storage == nil {
		t.Fatal("conformance: Storage is nil")
	}
	if env.DB == nil {
		t.Fatal("conformance: DB is nil")
	}
	if env.BlockUsers == nil {
		t.Fatal("conformance: BlockUsers is nil")
	}
	if env.WaitForLockWaiters == nil {
		t.Fatal("conformance: WaitForLockWaiters is nil")
	}
	if env.ColumnText == nil {
		t.Fatal("conformance: ColumnText is nil")
	}

	cases := []struct {
		name string
		run  func(*testing.T, Env)
	}{
		{"UserCreateAndGet", testUserCreateAndGet},
		{"UserNotFoundMapping", testUserNotFoundMapping},
		{"UserDuplicatePhone", testUserDuplicatePhone},
		{"UserEmailCaseInsensitiveUnique", testUserEmailCaseInsensitiveUnique},
		{"UserDefaultStatusActive", testUserDefaultStatusActive},
		{"UserUpdateRoleAndStatus", testUserUpdateRoleAndStatus},
		{"UserListAndCount", testUserListAndCount},
		{"UserListKeywordCaseInsensitive", testUserListKeywordCaseInsensitive},
		{"UserUpdatePasswordAndProfile", testUserUpdatePasswordAndProfile},
		{"UserPasswordCAS", testUserPasswordCAS},
		{"UserPasswordCASConcurrent", testUserPasswordCASConcurrent},
		{"UserLastAdminGuard", testUserLastAdminGuard},
		{"UserLastAdminGuardConcurrent", testUserLastAdminGuardConcurrent},
		{"UserLastAdminConcurrentPromotionWhenEmpty", testUserLastAdminConcurrentPromotionWhenEmpty},
		{"OAuthCreateAndGet", testOAuthCreateAndGet},
		{"OAuthDuplicate", testOAuthDuplicate},
		{"OAuthNotFoundMapping", testOAuthNotFoundMapping},
		{"WithUserOAuthTxCommit", testWithUserOAuthTxCommit},
		{"WithUserOAuthTxRollback", testWithUserOAuthTxRollback},
		{"TodoCreateAndGet", testTodoCreateAndGet},
		{"TodoUpdate", testTodoUpdate},
		{"TodoDelete", testTodoDelete},
		{"TodoCrossUserIsolation", testTodoCrossUserIsolation},
		{"TodoPaginationOrder", testTodoPaginationOrder},
		{"AuditCreateAppends", testAuditCreateAppends},
		{"AuditNullableOperatorTarget", testAuditNullableOperatorTarget},
		{"AuditNilMapsWriteJSONNull", testAuditNilMapsWriteJSONNull},
		{"AuditCreatedAtFromDB", testAuditCreatedAtFromDB},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := reset(context.Background(), env); err != nil {
				t.Fatalf("reset fixtures: %v", err)
			}
			tc.run(t, env)
		})
	}
}

func reset(ctx context.Context, env Env) error {
	for _, q := range []string{
		`DELETE FROM admin_audit_logs`,
		`DELETE FROM todos`,
		`DELETE FROM user_oauth`,
		`DELETE FROM users`,
	} {
		if _, err := env.DB.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

func newUserParams(role string) *repo.CreateUserParams {
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	hash := "hash"
	return &repo.CreateUserParams{
		Phone:        &phone,
		Email:        &email,
		PasswordHash: &hash,
		Nickname:     "conformance",
		Role:         role,
	}
}

func mustCreateUser(t *testing.T, env Env, in *repo.CreateUserParams) *repo.User {
	t.Helper()
	u, err := env.Storage.Users().Create(context.Background(), in)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u
}

func createUser(t *testing.T, env Env, role string) *repo.User {
	t.Helper()
	return mustCreateUser(t, env, newUserParams(role))
}

func uniquePhone() string {
	id := uuid.New()
	return fmt.Sprintf("137%08d", binary.BigEndian.Uint32(id[:4])%100000000)
}

func countActiveAdmins(t *testing.T, ctx context.Context, env Env) int {
	t.Helper()
	var n int
	if err := env.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role = 'admin' AND status = 'active'`).Scan(&n); err != nil {
		t.Fatalf("count active admins: %v", err)
	}
	return n
}

func collectResults(t *testing.T, ctx context.Context, results <-chan error, want int) []error {
	t.Helper()
	errs := make([]error, 0, want)
	for i := 0; i < want; i++ {
		select {
		case err := <-results:
			errs = append(errs, err)
		case <-ctx.Done():
			t.Fatalf("waiting for concurrent operations: %v", ctx.Err())
		}
	}
	return errs
}

// drainResults 只在失败路径调用：先释放阻塞，再给 goroutine 一个有界机会退出，
// 避免失败用例把写入泄漏到下一个用例。
func drainResults(results <-chan error, want int) {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for i := 0; i < want; i++ {
		select {
		case err := <-results:
			_ = err
		case <-timer.C:
			return
		}
	}
}
