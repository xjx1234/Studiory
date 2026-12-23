//go:build integration

// Package conformance 提供与具体实现无关的 repo.Storage 集成测试套件。
//
// 套件按业务域拆成多个入口（每域一个导出的 Run<Domain> 函数），
// 各自只校验用到的夹具。同一组断言分别跑在 PG（bun）与 MySQL（bun）上。
// 套件只验证 repo.Storage 承诺的行为；排序规则、
// 时间戳表示、CHECK 约束、pgx 与 performance_schema 探测等引擎细节
// 仍留在各驱动包和 internal/dbparity。
package conformance

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"slices"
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
	// 事务卡在“已读快照、尚未写入”的位置。RunUsers 必填。
	BlockUsers func(ctx context.Context, ids ...uuid.UUID) (release func() error, err error)

	// WaitForLockWaiters 在至少 want 个会话等待行锁后返回。必须轮询引擎自己的
	// 等待来源；固定 sleep 会与查询规划、连接建立产生竞态。RunUsers 必填。
	WaitForLockWaiters func(ctx context.Context, want int) error

	// ColumnText 把列按文本投影：PG 用 `col::text`，MySQL 用 `CAST(col AS CHAR)`。
	// 套件用它读回 uuid 与 JSON 列，不依赖各驱动对这两类值的 Scan 行为。
	// column 仅限套件内部固定列名，不得传入外部输入（该值会拼进 SQL）。RunAudit 必填。
	ColumnText func(column string) string
}

// 共享套件按业务域拆成多个入口。每个入口只校验自己用到的 Env 字段：
// harness 漏传必需夹具会在入口处直接失败，而不是让并发用例静默跳过。
// 每个 subtest 都从空业务表开始，不依赖用例顺序或残留数据。

type suiteCase struct {
	name string
	run  func(*testing.T, Env)
}

// RunUsers 执行 Users/OAuth/WithUserOAuthTx 用例；BlockUsers 与
// WaitForLockWaiters 必填（LastAdmin 并发用例依赖）。
func RunUsers(t *testing.T, env Env) {
	t.Helper()
	requireBase(t, env)
	if env.BlockUsers == nil {
		t.Fatal("conformance: BlockUsers is nil (required by LastAdmin concurrency cases)")
	}
	if env.WaitForLockWaiters == nil {
		t.Fatal("conformance: WaitForLockWaiters is nil (required by LastAdmin concurrency cases)")
	}
	runCases(t, env, []suiteCase{
		{"UserCreateAndGet", testUserCreateAndGet},
		{"UserNotFoundMapping", testUserNotFoundMapping},
		{"UserDuplicatePhone", testUserDuplicatePhone},
		{"UserEmailCaseInsensitiveUnique", testUserEmailCaseInsensitiveUnique},
		{"UserDefaultStatusActive", testUserDefaultStatusActive},
		{"UserUpdateRoleAndStatus", testUserUpdateRoleAndStatus},
		{"UserListAndCount", testUserListAndCount},
		{"UserListKeywordCaseInsensitive", testUserListKeywordCaseInsensitive},
		{"UserUpdatePasswordAndProfile", testUserUpdatePasswordAndProfile},
		{"UserProfileConcurrentPatch", testUserProfileConcurrentPatch},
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
	})
}

// RunTodos 执行 Todos 用例，只依赖 Storage 与 DB。
func RunTodos(t *testing.T, env Env) {
	t.Helper()
	requireBase(t, env)
	runCases(t, env, []suiteCase{
		{"TodoCreateAndGet", testTodoCreateAndGet},
		{"TodoUpdate", testTodoUpdate},
		{"TodoDelete", testTodoDelete},
		{"TodoCrossUserIsolation", testTodoCrossUserIsolation},
		{"TodoPaginationOrder", testTodoPaginationOrder},
	})
}

// RunAudit 执行 Audit 用例；ColumnText 必填。
func RunAudit(t *testing.T, env Env) {
	t.Helper()
	requireBase(t, env)
	if env.ColumnText == nil {
		t.Fatal("conformance: ColumnText is nil (required by Audit cases)")
	}
	runCases(t, env, []suiteCase{
		{"AuditCreateAppends", testAuditCreateAppends},
		{"AuditNullableOperatorTarget", testAuditNullableOperatorTarget},
		{"AuditNilMapsWriteJSONNull", testAuditNilMapsWriteJSONNull},
		{"AuditCreatedAtFromDB", testAuditCreatedAtFromDB},
	})
}

func requireBase(t *testing.T, env Env) {
	t.Helper()
	if env.Storage == nil {
		t.Fatal("conformance: Storage is nil")
	}
	if env.DB == nil {
		t.Fatal("conformance: DB is nil")
	}
}

// runCases 执行一组用例并在每个 subtest 前清空业务表。用例名在同一 harness
// 的父测试层级内必须唯一：各入口共享同一个父级 t，重名会被 go test 加
// #01 后缀，CI 注解随之漂移。各入口的用例名带域前缀（如 User/OAuth/Todo/Audit）
// 保证这一点。
func runCases(t *testing.T, env Env, cases []suiteCase) {
	t.Helper()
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
		// scaffold:conformance-reset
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

// sortIDsDesc 给创建时间相同的记录计算期望顺序，不依赖数据库返回顺序。
func sortIDsDesc(ids []uuid.UUID) {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(b[:], a[:]) })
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

// scaffold:conformance-suites
