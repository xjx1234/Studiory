//go:build integration

// Package pg 集成测试：用 testcontainers 起一个临时 PostgreSQL，
// 跑真实迁移后验证 repo 层 CRUD、唯一约束、NotFound 等行为。
//
// 运行方式（需要本机有 Docker）：
//
//	go test -tags=integration ./internal/repo/pg/...
//
// 不带 -tags=integration 时本文件不参与编译，普通单测与 CI 主测试任务不受影响。
package pg

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/repo/bunstore"
	"backend/internal/testutil/integration"
	"backend/migrations"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

var (
	testStore    *Store
	testBunDB    *bun.DB
	testBunStore *bunstore.Store
	// testDB 供共享 conformance 夹具直连 SQL；迁移句柄会被 ApplyMigrations
	// 关闭，不能复用，因此迁移完成后另行打开。
	testDB *sql.DB
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	container, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("app_test"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		log.Fatalf("start postgres container: %v", err)
	}

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = container.Terminate(ctx)
		log.Fatalf("connection string: %v", err)
	}

	migDB, err := sql.Open("postgres", dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		log.Fatalf("open migration connection: %v", err)
	}
	if err := integration.ApplyMigrations(migDB, "postgres", migrations.FS, "."); err != nil {
		_ = container.Terminate(ctx)
		log.Fatalf("apply migrations: %v", err)
	}
	testDB, err = sql.Open("postgres", dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		log.Fatalf("open conformance connection: %v", err)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		_ = testDB.Close()
		_ = container.Terminate(ctx)
		log.Fatalf("connect pool: %v", err)
	}

	testStore = NewStore(pool)

	bunSQL, err := sql.Open("pgx", dsn)
	if err != nil {
		pool.Close()
		_ = testDB.Close()
		_ = container.Terminate(ctx)
		log.Fatalf("open bun connection: %v", err)
	}
	testBunDB = bun.NewDB(bunSQL, pgdialect.New())
	testBunStore = bunstore.New(testBunDB, testStore)

	code := m.Run()

	testBunStore.Close()
	_ = testDB.Close()
	_ = container.Terminate(ctx)
	os.Exit(code)
}

// strPtr 返回字符串指针，方便构造可空字段。
func strPtr(s string) *string { return &s }

// uniquePhone 生成 137 号段的 11 位数字手机号，避开用例里的固定 138/139 号段。
func uniquePhone() string {
	id := uuid.New()
	return fmt.Sprintf("137%08d", binary.BigEndian.Uint32(id[:4])%100000000)
}

// disableActiveAdmins 临时禁用当前全部 active admin，并注册清理把原状态恢复。
func disableActiveAdmins(t *testing.T, ctx context.Context) {
	t.Helper()
	pool := testStore.Pool()

	rows, err := pool.Query(ctx,
		`SELECT id::text FROM users WHERE role = 'admin' AND status = 'active'`)
	if err != nil {
		t.Fatalf("list active admins: %v", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan active admin: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate active admins: %v", err)
	}
	rows.Close()

	if _, err := pool.Exec(ctx,
		`UPDATE users SET status = 'disabled' WHERE role = 'admin' AND status = 'active'`); err != nil {
		t.Fatalf("disable active admins: %v", err)
	}

	t.Cleanup(func() {
		if len(ids) == 0 {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupCtx,
			`UPDATE users SET status = 'active' WHERE id::text = ANY($1::text[])`, ids); err != nil {
			t.Errorf("restore active admins: %v", err)
		}
	})
}

func createTestUser(t *testing.T, role string) *repo.User {
	t.Helper()
	users := testStore.Users()
	u, err := users.Create(context.Background(), &repo.CreateUserParams{
		Phone:        strPtr(uniquePhone()),
		Email:        strPtr(uuid.NewString() + "@example.com"),
		PasswordHash: strPtr("hash"),
		Nickname:     "tester",
		Role:         role,
	})
	if err != nil {
		t.Fatalf("create test user: %v", err)
	}
	return u
}

// waitForLockWaiters 轮询 pg_locks，直到至少 want 个会话在等锁；
// 不靠固定 sleep 猜测两个请求何时到达数据库。
func waitForLockWaiters(t *testing.T, ctx context.Context, want int) {
	t.Helper()
	if err := pollLockWaiters(ctx, want); err != nil {
		t.Fatal(err)
	}
}

func pollLockWaiters(ctx context.Context, want int) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		err := testStore.Pool().QueryRow(ctx,
			`SELECT COUNT(DISTINCT pid) FROM pg_locks WHERE NOT granted`).Scan(&n)
		if err == nil && n >= want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %d lock waiters: last count = %d, err = %v", want, n, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for lock waiters: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// ── 用户 ───────────────────────────────────────────────────────────────────────

func TestUserRepo_CreateAndGet(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	created, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:        strPtr(phone),
		Email:        strPtr(email),
		PasswordHash: strPtr("hash"),
		Nickname:     "alice",
		Role:         repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == uuid.Nil {
		t.Fatal("expected non-nil user ID")
	}

	byID, err := users.GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if byID.Nickname != "alice" || byID.Role != repo.RoleUser {
		t.Errorf("GetByID mismatch: %+v", byID)
	}

	byPhone, err := users.GetByPhone(ctx, phone)
	if err != nil {
		t.Fatalf("GetByPhone: %v", err)
	}
	if byPhone.ID != created.ID {
		t.Errorf("GetByPhone ID = %v, want %v", byPhone.ID, created.ID)
	}

	byEmail, err := users.GetByEmail(ctx, email)
	if err != nil {
		t.Fatalf("GetByEmail: %v", err)
	}
	if byEmail.ID != created.ID {
		t.Errorf("GetByEmail ID = %v, want %v", byEmail.ID, created.ID)
	}
}

func TestUserRepo_DuplicatePhone_AlreadyExists(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	phone := uniquePhone()
	_, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    strPtr(phone),
		Nickname: "first",
		Role:     repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}

	_, err = users.Create(ctx, &repo.CreateUserParams{
		Phone:    strPtr(phone),
		Nickname: "second",
		Role:     repo.RoleUser,
	})
	if !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("duplicate phone error = %v, want ErrAlreadyExists", err)
	}
}

// TestUserRepo_EmailIsCaseInsensitiveUnique 验证 000005 的 lower(email) 表达式唯一索引，
// 并固定 repo 查询的大小写不敏感语义（MySQL 侧由 utf8mb4_unicode_ci 提供）。
//
// 服务层已把邮箱归一化，但直连 SQL、seed 脚本与历史数据都能旁路它；只要数据库仍区分大小写，
// 同一个人就能占下两个账号，而 MySQL（utf8mb4_unicode_ci）从来不允许——同一份代码换驱动即换语义。
func TestUserRepo_EmailIsCaseInsensitiveUnique(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	email := uuid.NewString() + "@example.com"
	if _, err := users.Create(ctx, &repo.CreateUserParams{
		Phone: strPtr(uniquePhone()), Email: strPtr(email), Nickname: "first", Role: repo.RoleUser,
	}); err != nil {
		t.Fatalf("first Create: %v", err)
	}

	if _, err := users.Create(ctx, &repo.CreateUserParams{
		Phone: strPtr(uniquePhone()), Email: strPtr(strings.ToUpper(email)), Nickname: "second", Role: repo.RoleUser,
	}); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("case-variant email error = %v, want ErrAlreadyExists", err)
	}

	// 查询侧也必须归一：小写存储、大小写混合输入，或混合大小写存储、归一化输入，都要命中同一行。
	got, err := users.GetByEmail(ctx, strings.ToUpper(email))
	if err != nil || got.Nickname != "first" {
		t.Fatalf("GetByEmail(upper of stored lower) = %+v, err = %v", got, err)
	}

	mixed := "Mixed-" + uuid.NewString() + "@Example.com"
	mixedPhone := uniquePhone()
	created, err := users.Create(ctx, &repo.CreateUserParams{
		Phone: &mixedPhone, Email: &mixed, Nickname: "mixed", Role: repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("create mixed-case email: %v", err)
	}
	got, err = users.GetByEmail(ctx, strings.ToLower(mixed))
	if err != nil || got.ID != created.ID {
		t.Fatalf("GetByEmail(lower of stored mixed) = %+v, err = %v; want %v", got, err, created.ID)
	}
}

func TestUserRepo_GetByID_NotFound(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	_, err := users.GetByID(ctx, uuid.New())
	if !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetByID(random) error = %v, want ErrNotFound", err)
	}
}

func TestUserRepo_DefaultStatusActive(t *testing.T) {
	u := createTestUser(t, repo.RoleUser)
	if u.Status != repo.StatusActive {
		t.Errorf("new user status = %q, want %q", u.Status, repo.StatusActive)
	}
}

func TestUserRepo_UpdateRoleAndStatus(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()
	u := createTestUser(t, repo.RoleUser)

	roleUpdated, err := users.UpdateRole(ctx, u.ID, repo.RoleAdmin)
	if err != nil {
		t.Fatalf("UpdateRole: %v", err)
	}
	if roleUpdated.Role != repo.RoleAdmin {
		t.Errorf("role = %q, want admin", roleUpdated.Role)
	}

	// u 已是 admin：再建一个 admin，避免禁用时命中「最后一个管理员」守卫
	// （守卫只允许禁用/降权非唯一 active admin）。
	createTestUser(t, repo.RoleAdmin)

	statusUpdated, err := users.UpdateStatus(ctx, u.ID, repo.StatusDisabled)
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if statusUpdated.Status != repo.StatusDisabled {
		t.Errorf("status = %q, want disabled", statusUpdated.Status)
	}

	if _, err := users.UpdateRole(ctx, uuid.New(), repo.RoleAdmin); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("UpdateRole(random) error = %v, want ErrNotFound", err)
	}
}

// TestUserRepo_LastAdminGuard 固定守卫边界：只拦截「降权/禁用唯一的 active admin」，
// 普通用户、已禁用账号一律放行。
//
// 回归背景：最初的守卫只写了 EXISTS(其他 active admin)，没判断目标本身是不是 admin，
// 导致库里没有 admin 时连禁用普通用户都会返回 ErrLastAdmin（CI 的 repo 集成测试先踩到）。
func TestUserRepo_LastAdminGuard(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	// 让本用例的前半段处于「没有任何 active admin」状态；cleanup 会恢复原 admin。
	disableActiveAdmins(t, ctx)

	admin := createTestUser(t, repo.RoleAdmin)
	if _, err := users.UpdateRole(ctx, admin.ID, repo.RoleUser); !errors.Is(err, repo.ErrLastAdmin) {
		t.Errorf("demoting the last admin error = %v, want ErrLastAdmin", err)
	}
	if _, err := users.UpdateStatus(ctx, admin.ID, repo.StatusDisabled); !errors.Is(err, repo.ErrLastAdmin) {
		t.Errorf("disabling the last admin error = %v, want ErrLastAdmin", err)
	}

	// 目标不是 active admin 时不得被拦截。
	plain := createTestUser(t, repo.RoleUser)
	if _, err := users.UpdateStatus(ctx, plain.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling a normal user must not be blocked: %v", err)
	}
	promoted := createTestUser(t, repo.RoleUser)
	if _, err := users.UpdateRole(ctx, promoted.ID, repo.RoleAdmin); err != nil {
		t.Errorf("promoting a normal user must not be blocked: %v", err)
	}

	// 有两个 active admin 时，允许降权/禁用其中一个。
	if _, err := users.UpdateRole(ctx, promoted.ID, repo.RoleUser); err != nil {
		t.Errorf("demoting one of two admins should succeed: %v", err)
	}
	createTestUser(t, repo.RoleAdmin)
	if _, err := users.UpdateStatus(ctx, admin.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling one of two admins should succeed: %v", err)
	}
}

// TestUserRepo_LastAdminGuard_Concurrent 复现跨行写偏斜：两个管理员互相降权。
// 旧实现把 EXISTS 守卫写在 UPDATE 内，两个事务各自锁住自己的目标行、以旧快照
// 看到对方仍是 active admin，于是双双放行，库里最终一个管理员都不剩。
//
// 这里用第三条连接先锁住两个目标行，把两个降权请求都挡在“持有快照、尚未写入”
// 的位置，再一起放行；正确的实现必须让一个成功、另一个返回 ErrLastAdmin。
func TestUserRepo_LastAdminGuard_Concurrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	users := testStore.Users()

	// 先清掉其他用例留下的 active admin，保证本轮只有 A/B 两个；cleanup 会恢复原 admin。
	disableActiveAdmins(t, ctx)

	a := createTestUser(t, repo.RoleAdmin)
	b := createTestUser(t, repo.RoleAdmin)

	blocker, err := testStore.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	rows, err := blocker.Query(ctx,
		`SELECT id::text FROM users WHERE id IN ($1::uuid, $2::uuid) ORDER BY id FOR UPDATE`,
		a.ID.String(), b.ID.String())
	if err != nil {
		_ = blocker.Rollback(ctx)
		t.Fatalf("block admin rows: %v", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			_ = blocker.Rollback(ctx)
			t.Fatalf("scan locked admin: %v", err)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		_ = blocker.Rollback(ctx)
		t.Fatalf("iterate locked admins: %v", err)
	}
	rows.Close()

	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []uuid.UUID{a.ID, b.ID} {
		go func(id uuid.UUID) {
			<-start
			_, err := users.UpdateRole(ctx, id, repo.RoleUser)
			results <- err
		}(id)
	}
	close(start)

	// 等两个请求都到达数据库并阻塞在行锁上，再释放 blocker；不靠固定 sleep。
	waitForLockWaiters(t, ctx, 2)
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatalf("release blocker: %v", err)
	}

	var errs []error
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			errs = append(errs, err)
		case <-ctx.Done():
			t.Fatalf("waiting for concurrent demotions: %v", ctx.Err())
		}
	}

	success, lastAdmin := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, repo.ErrLastAdmin):
			lastAdmin++
		default:
			t.Fatalf("unexpected demotion error: %v", err)
		}
	}
	if success != 1 || lastAdmin != 1 {
		t.Fatalf("concurrent demotions = success %d, ErrLastAdmin %d; want 1/1", success, lastAdmin)
	}

	var active int
	if err := testStore.Pool().QueryRow(ctx,
		`SELECT COUNT(*) FROM users WHERE role = 'admin' AND status = 'active'`).Scan(&active); err != nil {
		t.Fatalf("count active admins: %v", err)
	}
	if active != 1 {
		t.Fatalf("active admins after concurrent demotions = %d, want 1", active)
	}
}

func TestUserRepo_ListAndCount_KeywordAndStatusFilter(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	marker := uuid.NewString()[0:8]
	nick := "list-" + marker
	// 两个 active、一个 disabled，昵称含唯一 marker 便于过滤定位
	for i := 0; i < 2; i++ {
		if _, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    strPtr(uniquePhone()),
			Nickname: nick,
			Role:     repo.RoleUser,
		}); err != nil {
			t.Fatalf("create active user: %v", err)
		}
	}
	disabled, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    strPtr(uniquePhone()),
		Nickname: nick,
		Role:     repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("create user to disable: %v", err)
	}
	if _, err := users.UpdateStatus(ctx, disabled.ID, repo.StatusDisabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}

	// 关键字过滤：应命中 3 个
	total, err := users.Count(ctx, nick, "")
	if err != nil {
		t.Fatalf("Count(keyword): %v", err)
	}
	if total != 3 {
		t.Errorf("Count(keyword) = %d, want 3", total)
	}

	// 关键字 + 状态过滤：disabled 只有 1 个
	disabledTotal, err := users.Count(ctx, nick, repo.StatusDisabled)
	if err != nil {
		t.Fatalf("Count(keyword,disabled): %v", err)
	}
	if disabledTotal != 1 {
		t.Errorf("Count(keyword,disabled) = %d, want 1", disabledTotal)
	}

	// 关键字 + 状态过滤：List 与 Count 必须给出同一个子集。
	disabledList, err := users.List(ctx, &repo.ListUsersParams{
		Keyword: nick, Status: repo.StatusDisabled, Limit: 10,
	})
	if err != nil {
		t.Fatalf("List(keyword,disabled): %v", err)
	}
	if len(disabledList) != 1 {
		t.Errorf("List(keyword,disabled) len = %d, want 1", len(disabledList))
	}

	// 分页：page_size=2 应返回 2 条，第二页剩 1 条。
	list, err := users.List(ctx, &repo.ListUsersParams{Keyword: nick, Limit: 2, Offset: 0})
	if err != nil {
		t.Fatalf("List(page 1): %v", err)
	}
	if len(list) != 2 {
		t.Errorf("List(page 1) len = %d, want 2 (page size)", len(list))
	}
	page2, err := users.List(ctx, &repo.ListUsersParams{Keyword: nick, Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("List(page 2): %v", err)
	}
	if len(page2) != 1 {
		t.Errorf("List(page 2) len = %d, want 1", len(page2))
	}
}

// TestUserRepo_ListAndCount_KeywordIsCaseInsensitive 固定后台搜索的大小写语义：
// 存混合大小写昵称、用小写关键字，Count/List 都必须命中。PG 靠 ILIKE，
// MySQL 靠列上的 utf8mb4_unicode_ci；两边不能一个能搜到一个搜不到。
func TestUserRepo_ListAndCount_KeywordIsCaseInsensitive(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	marker := uuid.NewString()[0:8]
	nick := "LIST-" + strings.ToUpper(marker)
	created, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    strPtr(uniquePhone()),
		Nickname: nick,
		Role:     repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("create mixed-case nickname user: %v", err)
	}

	keyword := strings.ToLower(nick)
	total, err := users.Count(ctx, keyword, "")
	if err != nil {
		t.Fatalf("Count(lower keyword): %v", err)
	}
	if total != 1 {
		t.Errorf("Count(lower keyword) = %d, want 1", total)
	}

	list, err := users.List(ctx, &repo.ListUsersParams{Keyword: keyword, Limit: 10})
	if err != nil {
		t.Fatalf("List(lower keyword): %v", err)
	}
	if len(list) != 1 || list[0].ID != created.ID {
		t.Errorf("List(lower keyword) = %+v, want only %v", list, created.ID)
	}
}

func TestUserRepo_UpdatePasswordAndProfile(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()
	u := createTestUser(t, repo.RoleUser)

	updated, err := users.UpdatePassword(ctx, u.ID, "new-hash")
	if err != nil {
		t.Fatalf("UpdatePassword: %v", err)
	}
	if updated.PasswordHash == nil || *updated.PasswordHash != "new-hash" {
		t.Errorf("password not updated: %+v", updated.PasswordHash)
	}

	profile, err := users.UpdateProfile(ctx, u.ID, "bob", "http://avatar")
	if err != nil {
		t.Fatalf("UpdateProfile: %v", err)
	}
	if profile.Nickname != "bob" || profile.Avatar != "http://avatar" {
		t.Errorf("profile not updated: %+v", profile)
	}
}

// TestUserRepo_UpdatePasswordIfUnchanged 固定 CAS 改密契约：expectedHash 匹配才写入；
// stale expected 与不存在的用户都返回 (false, nil)，不映射 ErrNotFound——
// 调用方只关心是否抢到写权。
func TestUserRepo_UpdatePasswordIfUnchanged(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	oldHash := "old-hash"
	u, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:        strPtr(uniquePhone()),
		Email:        strPtr(uuid.NewString() + "@example.com"),
		PasswordHash: &oldHash,
		Nickname:     "cas-user",
		Role:         repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ok, err := users.UpdatePasswordIfUnchanged(ctx, u.ID, oldHash, "new-hash")
	if err != nil {
		t.Fatalf("CAS(match): %v", err)
	}
	if !ok {
		t.Fatal("CAS(match) = false, want true")
	}
	got, err := users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetByID after CAS: %v", err)
	}
	if got.PasswordHash == nil || *got.PasswordHash != "new-hash" {
		t.Errorf("password after CAS = %v, want new-hash", got.PasswordHash)
	}

	// stale expected hash：必须放弃写入，不能把用户刚改的 new-hash 覆盖回去。
	ok, err = users.UpdatePasswordIfUnchanged(ctx, u.ID, oldHash, "stale-write")
	if err != nil {
		t.Fatalf("CAS(stale): %v", err)
	}
	if ok {
		t.Error("CAS(stale) = true, want false")
	}
	got, err = users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetByID after stale CAS: %v", err)
	}
	if got.PasswordHash == nil || *got.PasswordHash != "new-hash" {
		t.Errorf("password after stale CAS = %v, want new-hash", got.PasswordHash)
	}

	// 不存在的用户也返回 (false, nil)：CAS 的“没抢到”与“记录不存在”不区分。
	ok, err = users.UpdatePasswordIfUnchanged(ctx, uuid.New(), oldHash, "other-hash")
	if err != nil {
		t.Fatalf("CAS(missing): %v", err)
	}
	if ok {
		t.Error("CAS(missing) = true, want false")
	}
}

// TestUserRepo_UpdatePasswordIfUnchanged_Concurrent 验证 CAS 的原子性：
// 两个并发请求都以同一个旧 hash 为 expected，只能有一个写入成功；
// 若实现退化成“先 GET 再 UPDATE”，两个都可能成功并互相覆盖。
func TestUserRepo_UpdatePasswordIfUnchanged_Concurrent(t *testing.T) {
	ctx := context.Background()
	users := testStore.Users()

	oldHash := "old-hash"
	u, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:        strPtr(uniquePhone()),
		Email:        strPtr(uuid.NewString() + "@example.com"),
		PasswordHash: &oldHash,
		Nickname:     "cas-race",
		Role:         repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	const iterations = 20
	for i := 0; i < iterations; i++ {
		if _, err := users.UpdatePassword(ctx, u.ID, oldHash); err != nil {
			t.Fatalf("iteration %d reset: %v", i, err)
		}

		type result struct {
			ok   bool
			hash string
			err  error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for _, hash := range []string{"new-a", "new-b"} {
			go func(hash string) {
				<-start
				ok, err := users.UpdatePasswordIfUnchanged(ctx, u.ID, oldHash, hash)
				results <- result{ok: ok, hash: hash, err: err}
			}(hash)
		}
		close(start)

		first, second := <-results, <-results
		if first.err != nil || second.err != nil {
			t.Fatalf("iteration %d: CAS errors: %v / %v", i, first.err, second.err)
		}
		if first.ok == second.ok {
			t.Fatalf("iteration %d: ok = %v / %v, want exactly one winner", i, first.ok, second.ok)
		}
		winner := first
		if !winner.ok {
			winner = second
		}
		got, err := users.GetByID(ctx, u.ID)
		if err != nil {
			t.Fatalf("iteration %d GetByID: %v", i, err)
		}
		if got.PasswordHash == nil || *got.PasswordHash != winner.hash {
			t.Fatalf("iteration %d: password = %v, want winner %q", i, got.PasswordHash, winner.hash)
		}
	}
}

// ── OAuth ──────────────────────────────────────────────────────────────────────

func TestOAuthRepo_CreateAndGet(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, repo.RoleUser)
	oauth := testStore.OAuth()

	openID := uuid.NewString()
	created, err := oauth.CreateOAuth(ctx, u.ID, "wechat", openID)
	if err != nil {
		t.Fatalf("CreateOAuth: %v", err)
	}
	if created.UserID != u.ID {
		t.Errorf("CreateOAuth UserID = %v, want %v", created.UserID, u.ID)
	}

	got, err := oauth.GetOAuth(ctx, "wechat", openID)
	if err != nil {
		t.Fatalf("GetOAuth: %v", err)
	}
	if got.OpenID != openID {
		t.Errorf("GetOAuth OpenID = %q, want %q", got.OpenID, openID)
	}

	gotUser, err := oauth.GetUserByOAuth(ctx, "wechat", openID)
	if err != nil {
		t.Fatalf("GetUserByOAuth: %v", err)
	}
	if gotUser.ID != u.ID {
		t.Errorf("GetUserByOAuth ID = %v, want %v", gotUser.ID, u.ID)
	}
}

func TestOAuthRepo_Duplicate_AlreadyExists(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, repo.RoleUser)
	oauth := testStore.OAuth()

	openID := uuid.NewString()
	if _, err := oauth.CreateOAuth(ctx, u.ID, "google", openID); err != nil {
		t.Fatalf("first CreateOAuth: %v", err)
	}
	_, err := oauth.CreateOAuth(ctx, u.ID, "google", openID)
	if !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("duplicate oauth error = %v, want ErrAlreadyExists", err)
	}
}

func TestOAuthRepo_GetOAuth_NotFound(t *testing.T) {
	ctx := context.Background()
	oauth := testStore.OAuth()

	_, err := oauth.GetOAuth(ctx, "apple", uuid.NewString())
	if !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetOAuth(random) error = %v, want ErrNotFound", err)
	}
}

// ── Todo ───────────────────────────────────────────────────────────────────────

func TestTodoRepo_CRUD(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, repo.RoleUser)
	todos := testStore.Todos()

	created, err := todos.Create(ctx, u.ID, "first todo")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Title != "first todo" || created.Done {
		t.Errorf("unexpected created todo: %+v", created)
	}

	got, err := todos.GetByIDAndUserID(ctx, created.ID, u.ID)
	if err != nil {
		t.Fatalf("GetByIDAndUserID: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("Get ID = %v, want %v", got.ID, created.ID)
	}

	count, err := todos.CountByUserID(ctx, u.ID)
	if err != nil {
		t.Fatalf("CountByUserID: %v", err)
	}
	if count != 1 {
		t.Errorf("count = %d, want 1", count)
	}

	list, err := todos.ListByUserIDPaginated(ctx, u.ID, 10, 0)
	if err != nil {
		t.Fatalf("ListByUserIDPaginated: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("list len = %d, want 1", len(list))
	}

	updated, err := todos.Update(ctx, created.ID, u.ID, "updated", true)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Title != "updated" || !updated.Done {
		t.Errorf("unexpected updated todo: %+v", updated)
	}
}

func TestTodoRepo_Delete_NotFoundOnSecondDelete(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, repo.RoleUser)
	todos := testStore.Todos()

	created, err := todos.Create(ctx, u.ID, "to delete")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := todos.Delete(ctx, created.ID, u.ID); err != nil {
		t.Fatalf("first Delete: %v", err)
	}

	// 第二次删除：记录已不存在 → ErrNotFound（验证 DeleteTodo RETURNING + wrapErr）
	if err := todos.Delete(ctx, created.ID, u.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("second Delete error = %v, want ErrNotFound", err)
	}
}

func TestTodoRepo_Get_NotFound(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, repo.RoleUser)
	todos := testStore.Todos()

	_, err := todos.GetByIDAndUserID(ctx, uuid.New(), u.ID)
	if !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Get(random) error = %v, want ErrNotFound", err)
	}
}

// TestTodoRepo_Pagination 固定分页行为：总数、页大小、页间不重不漏。
func TestTodoRepo_Pagination(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, repo.RoleUser)
	todos := testStore.Todos()

	ids := make(map[uuid.UUID]struct{}, 3)
	for _, title := range []string{"first", "second", "third"} {
		todo, err := todos.Create(ctx, u.ID, title)
		if err != nil {
			t.Fatalf("Create(%q): %v", title, err)
		}
		ids[todo.ID] = struct{}{}
		// created_at 是分页排序键；拉开 2ms，避免同微秒导致页边界不稳定。
		time.Sleep(2 * time.Millisecond)
	}

	count, err := todos.CountByUserID(ctx, u.ID)
	if err != nil {
		t.Fatalf("CountByUserID: %v", err)
	}
	if count != 3 {
		t.Errorf("count = %d, want 3", count)
	}

	page1, err := todos.ListByUserIDPaginated(ctx, u.ID, 2, 0)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	page2, err := todos.ListByUserIDPaginated(ctx, u.ID, 2, 2)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page1) != 2 {
		t.Errorf("page 1 len = %d, want 2", len(page1))
	}
	if len(page2) != 1 {
		t.Errorf("page 2 len = %d, want 1", len(page2))
	}

	seen := make(map[uuid.UUID]struct{}, 3)
	for _, page := range [][]repo.Todo{page1, page2} {
		for _, todo := range page {
			if _, ok := ids[todo.ID]; !ok {
				t.Errorf("unexpected todo %v in pagination", todo.ID)
			}
			if _, dup := seen[todo.ID]; dup {
				t.Errorf("todo %v appears on both pages", todo.ID)
			}
			seen[todo.ID] = struct{}{}
		}
	}
	if len(seen) != len(ids) {
		t.Errorf("pagination covered %d todos, want %d", len(seen), len(ids))
	}
}

// ── 事务 ───────────────────────────────────────────────────────────────────────

func TestStore_WithinTx_Rollback(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("rollback please")

	phone := uniquePhone()
	err := testStore.WithinTx(ctx, func(txStore *Store) error {
		if _, err := txStore.Users().Create(ctx, &repo.CreateUserParams{
			Phone:    strPtr(phone),
			Nickname: "tx-user",
			Role:     repo.RoleUser,
		}); err != nil {
			return err
		}
		return sentinel // 触发回滚
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithinTx err = %v, want sentinel", err)
	}

	// 回滚后该用户不应存在
	if _, err := testStore.Users().GetByPhone(ctx, phone); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("after rollback GetByPhone err = %v, want ErrNotFound", err)
	}
}

// TestStore_WithUserOAuthTx_Commit 验证 users 与 user_oauth 同事务提交：
// 回调返回后，两条记录都必须对事务外的连接可见（含 OAuth JOIN）。
func TestStore_WithUserOAuthTx_Commit(t *testing.T) {
	ctx := context.Background()
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	const provider = "wechat"
	openID := uuid.NewString()

	var userID uuid.UUID
	err := testStore.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
		u, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    strPtr(phone),
			Email:    strPtr(email),
			Nickname: "tx-user",
			Role:     repo.RoleUser,
		})
		if err != nil {
			return err
		}
		userID = u.ID
		_, err = oauth.CreateOAuth(ctx, u.ID, provider, openID)
		return err
	})
	if err != nil {
		t.Fatalf("WithUserOAuthTx: %v", err)
	}
	if userID == uuid.Nil {
		t.Fatal("WithUserOAuthTx callback did not run")
	}

	got, err := testStore.Users().GetByID(ctx, userID)
	if err != nil {
		t.Fatalf("GetByID after commit: %v", err)
	}
	if got.Email == nil || *got.Email != email {
		t.Errorf("committed user email = %v, want %q", got.Email, email)
	}
	if _, err := testStore.Users().GetByPhone(ctx, phone); err != nil {
		t.Errorf("GetByPhone after commit: %v", err)
	}
	if _, err := testStore.Users().GetByEmail(ctx, email); err != nil {
		t.Errorf("GetByEmail after commit: %v", err)
	}

	link, err := testStore.OAuth().GetOAuth(ctx, provider, openID)
	if err != nil {
		t.Fatalf("GetOAuth after commit: %v", err)
	}
	if link.UserID != userID {
		t.Errorf("GetOAuth UserID = %v, want %v", link.UserID, userID)
	}
	byOAuth, err := testStore.OAuth().GetUserByOAuth(ctx, provider, openID)
	if err != nil {
		t.Fatalf("GetUserByOAuth after commit: %v", err)
	}
	if byOAuth.ID != userID {
		t.Errorf("GetUserByOAuth ID = %v, want %v", byOAuth.ID, userID)
	}
}

// TestStore_WithUserOAuthTx_Rollback 验证回调报错时用户与 OAuth 绑定一起回滚，
// 不会留下“有用户、没绑定”或反之的半成品。
func TestStore_WithUserOAuthTx_Rollback(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("rollback please")
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	const provider = "wechat"
	openID := uuid.NewString()

	err := testStore.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
		u, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    strPtr(phone),
			Email:    strPtr(email),
			Nickname: "tx-rollback",
			Role:     repo.RoleUser,
		})
		if err != nil {
			return err
		}
		if _, err := oauth.CreateOAuth(ctx, u.ID, provider, openID); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithUserOAuthTx err = %v, want sentinel", err)
	}

	if _, err := testStore.Users().GetByPhone(ctx, phone); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("user row survived rollback: GetByPhone err = %v", err)
	}
	if _, err := testStore.Users().GetByEmail(ctx, email); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("user row survived rollback: GetByEmail err = %v", err)
	}
	if _, err := testStore.OAuth().GetOAuth(ctx, provider, openID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("oauth row survived rollback: err = %v", err)
	}
}
