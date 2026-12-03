//go:build integration

// Package mysql 集成测试：用 testcontainers 起一个临时 MySQL，灌入真实迁移后
// 验证与 PG 侧等价的关键行为。重点锁死移植回归点：
//  1. GetUserByOAuth JOIN 列名歧义（Error 1052）；
//  2. DATETIME 时区漂移（必须与 UTC 对齐，不允许偏移服务器本地时区）；
//  3. users.role / users.status 的 CHECK 约束必须生效；
//  4. 身份列的大小写语义（CAS、OAuth 身份、枚举）与 PG 对齐；
//  5. LastAdmin 守卫在并发降权下不能放空管理员集合。
//
// 与 PG 侧同构：TestMain 起一个容器供整包复用（MySQL 8.4 初始化要几十秒，
// 每个用例起一个容器会显著拖慢并逼近 go test 默认 10m 超时）。
//
// 运行方式（需要本机有 Docker）：
//
//	go test -tags=integration ./internal/repo/mysql/...
//
// 不带 -tags=integration 时本文件不参与编译，普通单测不受影响。
package mysql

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
	"backend/internal/store"
	"backend/internal/testutil/integration"

	"github.com/google/uuid"
)

var (
	testStorage repo.Storage
	// testDB 保留底层连接，供需要直连 SQL 的用例（如重置 admin 状态）使用。
	testDB *sql.DB
	// testMigrationDSN 打开 multiStatements，供迁移升级路径测试直连（与生产迁移同款）。
	testMigrationDSN string
	// testAdminDSN 是 root 连接，仅用于读取 performance_schema 的全局锁等待。
	testAdminDSN string
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	mysqlEnv, err := integration.StartMySQL(ctx)
	if err != nil {
		log.Fatalf("start mysql: %v", err)
	}
	testMigrationDSN = mysqlEnv.MigrationDSN
	testAdminDSN = mysqlEnv.AdminDSN

	db, err := store.NewMySQL(ctx, mysqlEnv.DSN, store.MySQLOptions{MaxOpenConns: 4}, nil)
	if err != nil {
		mysqlEnv.Close(ctx)
		log.Fatalf("connect mysql: %v", err)
	}

	testStorage = NewStore(db)
	testDB = db

	code := m.Run()

	db.Close()
	mysqlEnv.Close(ctx)
	os.Exit(code)
}

func createTestUser(t *testing.T, phone string) *repo.User {
	t.Helper()
	u, err := testStorage.Users().Create(context.Background(), &repo.CreateUserParams{
		Phone:    &phone,
		Nickname: "it-user",
		Role:     "user",
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u
}

// uniquePhone 生成 137 号段的 11 位数字手机号，避开用例里的固定 138/139 号段。
func uniquePhone() string {
	id := uuid.New()
	return fmt.Sprintf("137%08d", binary.BigEndian.Uint32(id[:4])%100000000)
}

// disableActiveAdmins 临时禁用当前全部 active admin，并注册清理把原状态恢复。
// 用例需要「没有任何 active admin」的前置条件；清理只恢复进入用例前就 active 的行，
// 不掩盖用例内新建/修改的数据。
func disableActiveAdmins(t *testing.T, ctx context.Context) {
	t.Helper()

	rows, err := testDB.QueryContext(ctx,
		`SELECT id FROM users WHERE role=? AND status=?`, repo.RoleAdmin, repo.StatusActive)
	if err != nil {
		t.Fatalf("list active admins: %v", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			t.Fatalf("scan active admin: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("iterate active admins: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close active admin rows: %v", err)
	}

	if _, err := testDB.ExecContext(ctx,
		`UPDATE users SET status=? WHERE role=? AND status=?`,
		repo.StatusDisabled, repo.RoleAdmin, repo.StatusActive); err != nil {
		t.Fatalf("disable active admins: %v", err)
	}

	t.Cleanup(func() {
		if len(ids) == 0 {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		placeholders := make([]string, len(ids))
		args := make([]any, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args[i] = id
		}
		if _, err := testDB.ExecContext(cleanupCtx,
			`UPDATE users SET status=? WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
			append([]any{repo.StatusActive}, args...)...); err != nil {
			t.Errorf("restore active admins: %v", err)
		}
	})
}

// waitForLockWaiters 轮询 performance_schema，直到至少 want 个事务在等锁。
// 用 root 连接读取全局等待；test 用户没有 PROCESS 权限时看不到其他会话。
func waitForLockWaiters(t *testing.T, ctx context.Context, want int) {
	t.Helper()
	if err := pollLockWaiters(ctx, want); err != nil {
		t.Fatal(err)
	}
}

func pollLockWaiters(ctx context.Context, want int) error {
	db, err := sql.Open("mysql", testAdminDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		err := db.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT REQUESTING_ENGINE_TRANSACTION_ID)
			  FROM performance_schema.data_lock_waits`).Scan(&n)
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

func createUserWithRole(t *testing.T, role string) *repo.User {
	t.Helper()
	phone := uniquePhone()
	u, err := testStorage.Users().Create(context.Background(), &repo.CreateUserParams{
		Phone:    &phone,
		Nickname: "it-user",
		Role:     role,
	})
	if err != nil {
		t.Fatalf("create %s user: %v", role, err)
	}
	return u
}

// TestGetUserByOAuth 锁死 JOIN 列名歧义 bug：users 与 user_oauth 同有
// id/created_at，裸列名直接报 Error 1052，OAuth 登录链路必挂。
func TestGetUserByOAuth(t *testing.T) {
	ctx := context.Background()

	want := createTestUser(t, "13800000001")
	const openID = "openid-oauth-test"

	if _, err := testStorage.OAuth().CreateOAuth(ctx, want.ID, "wechat", openID); err != nil {
		t.Fatalf("CreateOAuth: %v", err)
	}

	got, err := testStorage.OAuth().GetUserByOAuth(ctx, "wechat", openID)
	if err != nil {
		t.Fatalf("GetUserByOAuth: %v", err)
	}
	if got.ID != want.ID {
		t.Errorf("GetUserByOAuth ID = %v, want %v", got.ID, want.ID)
	}
	if got.Nickname != "it-user" {
		t.Errorf("GetUserByOAuth Nickname = %q, want %q", got.Nickname, "it-user")
	}

	// 未绑定的 open_id 必须映射为 ErrNotFound
	if _, err := testStorage.OAuth().GetUserByOAuth(ctx, "wechat", "openid-missing"); err != repo.ErrNotFound {
		t.Errorf("GetUserByOAuth(missing) err = %v, want ErrNotFound", err)
	}
}

// TestTimestampsUseUTC 锁死时区漂移 bug：写入后回读的 CreatedAt 必须与 UTC
// 当前时间对齐（±2 分钟），不允许偏移服务器本地时区（历史 bug 为 +8h）。
func TestTimestampsUseUTC(t *testing.T) {
	u := createTestUser(t, "13800000002")

	drift := time.Since(u.CreatedAt.UTC())
	if drift < -2*time.Minute || drift > 2*time.Minute {
		t.Errorf("created_at drift from now = %v (CreatedAt=%v, now=%v); want |drift| <= 2m",
			drift, u.CreatedAt, time.Now().UTC())
	}
	if u.CreatedAt.Location() != time.UTC {
		t.Errorf("created_at location = %v, want UTC", u.CreatedAt.Location())
	}
}

// TestCheckConstraints 锁死 CHECK 缺失 bug：非法 role/status 必须被拒绝，
// 与 PG 侧 000001/000003 的约束语义一致。
func TestCheckConstraints(t *testing.T) {
	ctx := context.Background()

	u := createTestUser(t, "13800000003")

	if _, err := testStorage.Users().UpdateStatus(ctx, u.ID, "banned"); err == nil {
		t.Error("UpdateStatus(banned) = nil, want CHECK violation")
	}
	if _, err := testStorage.Users().UpdateRole(ctx, u.ID, "superuser"); err == nil {
		t.Error("UpdateRole(superuser) = nil, want CHECK violation")
	}
	// 大小写变体不是合法枚举：000005 把 role/status 改成 utf8mb4_bin 后，
	// 旧 ci CHECK 会接受的 'ADMIN'/'ACTIVE' 必须被拒绝。
	if _, err := testStorage.Users().UpdateRole(ctx, u.ID, "ADMIN"); err == nil {
		t.Error("UpdateRole(ADMIN) = nil, want CHECK violation")
	}
	if _, err := testStorage.Users().UpdateStatus(ctx, u.ID, "ACTIVE"); err == nil {
		t.Error("UpdateStatus(ACTIVE) = nil, want CHECK violation")
	}

	// 合法值必须仍然可用
	if _, err := testStorage.Users().UpdateStatus(ctx, u.ID, "disabled"); err != nil {
		t.Errorf("UpdateStatus(disabled): %v", err)
	}
	if _, err := testStorage.Users().UpdateRole(ctx, u.ID, "admin"); err != nil {
		t.Errorf("UpdateRole(admin): %v", err)
	}
}

// TestEmailUniqueIsCaseInsensitive 锁定 MySQL 侧的既有语义：000001 的表级
// utf8mb4_unicode_ci 让 email 的 UNIQUE 天然不区分大小写。PG 侧靠 000005 的
// lower(email) 表达式唯一索引对齐——两个驱动必须给同一个答案，否则换一次驱动
// 就变成「同一个邮箱能注册出两个账号」。
func TestEmailUniqueIsCaseInsensitive(t *testing.T) {
	ctx := context.Background()

	phoneA, phoneB := "13800000091", "13800000092"
	emailUpper, emailLower := "IT-CaseRound@example.com", "it-caseround@example.com"

	if _, err := testStorage.Users().Create(ctx, &repo.CreateUserParams{
		Phone: &phoneA, Email: &emailUpper, Nickname: "first", Role: "user",
	}); err != nil {
		t.Fatalf("create first user: %v", err)
	}

	if _, err := testStorage.Users().Create(ctx, &repo.CreateUserParams{
		Phone: &phoneB, Email: &emailLower, Nickname: "second", Role: "user",
	}); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("case-variant email Create error = %v, want ErrAlreadyExists", err)
	}

	// 存储形态是大小写混合时，归一化后的查询也必须命中同一行。
	mixed := "Mixed-" + uuid.NewString() + "@Example.com"
	mixedPhone := uniquePhone()
	created, err := testStorage.Users().Create(ctx, &repo.CreateUserParams{
		Phone: &mixedPhone, Email: &mixed, Nickname: "mixed", Role: "user",
	})
	if err != nil {
		t.Fatalf("create mixed-case email: %v", err)
	}
	got, err := testStorage.Users().GetByEmail(ctx, strings.ToLower(mixed))
	if err != nil {
		t.Fatalf("GetByEmail(lower mixed): %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("GetByEmail(lower mixed) ID = %v, want %v", got.ID, created.ID)
	}
}

// TestIdentityCaseSensitivity 锁定 000005 的 bin 语义：password_hash 的 CAS 比较、
// open_id/provider 的等值与唯一键都必须区分大小写，否则 MySQL 的 ci 排序规则会让
// 大小写不同的 OAuth 身份互相覆盖，或让改密 CAS 命中错误的旧 hash。
func TestIdentityCaseSensitivity(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()
	oauth := testStorage.OAuth()

	// 本用例会写入 'WeChat' 这类混合大小写 provider；删用户会级联清掉绑定，
	// 避免同包后续的 000005 回放被 provider 预检挡住。
	var created []uuid.UUID
	t.Cleanup(func() {
		if len(created) == 0 {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		placeholders := make([]string, len(created))
		args := make([]any, len(created))
		for i, id := range created {
			placeholders[i] = "?"
			args[i] = id.String()
		}
		if _, err := testDB.ExecContext(cleanupCtx,
			`DELETE FROM users WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...); err != nil {
			t.Errorf("cleanup identity users: %v", err)
		}
	})

	// CAS：expected hash 仅大小写不同不得命中。
	hash := "AbC-Hash"
	phone := uniquePhone()
	u, err := users.Create(ctx, &repo.CreateUserParams{
		Phone: &phone, PasswordHash: &hash, Nickname: "case-cas", Role: repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("create CAS user: %v", err)
	}
	created = append(created, u.ID)
	ok, err := users.UpdatePasswordIfUnchanged(ctx, u.ID, "abc-hash", "wrong-hash")
	if err != nil {
		t.Fatalf("CAS(wrong case): %v", err)
	}
	if ok {
		t.Error("CAS(wrong case) = true, want false")
	}
	got, err := users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetByID after wrong-case CAS: %v", err)
	}
	if got.PasswordHash == nil || *got.PasswordHash != hash {
		t.Errorf("password after wrong-case CAS = %v, want %q", got.PasswordHash, hash)
	}
	ok, err = users.UpdatePasswordIfUnchanged(ctx, u.ID, hash, "new-hash")
	if err != nil {
		t.Fatalf("CAS(exact case): %v", err)
	}
	if !ok {
		t.Error("CAS(exact case) = false, want true")
	}

	// open_id：仅大小写不同的绑定是两个身份，不能互相命中唯一键。
	u1 := createUserWithRole(t, repo.RoleUser)
	created = append(created, u1.ID)
	u2 := createUserWithRole(t, repo.RoleUser)
	created = append(created, u2.ID)
	if _, err := oauth.CreateOAuth(ctx, u1.ID, "wechat", "OpenID-Case"); err != nil {
		t.Fatalf("CreateOAuth(OpenID-Case): %v", err)
	}
	if _, err := oauth.CreateOAuth(ctx, u2.ID, "wechat", "openid-case"); err != nil {
		t.Fatalf("CreateOAuth(openid-case): %v", err)
	}
	gotUser, err := oauth.GetUserByOAuth(ctx, "wechat", "OpenID-Case")
	if err != nil || gotUser.ID != u1.ID {
		t.Fatalf("GetUserByOAuth(OpenID-Case) = %+v, err = %v; want %v", gotUser, err, u1.ID)
	}
	gotUser, err = oauth.GetUserByOAuth(ctx, "wechat", "openid-case")
	if err != nil || gotUser.ID != u2.ID {
		t.Fatalf("GetUserByOAuth(openid-case) = %+v, err = %v; want %v", gotUser, err, u2.ID)
	}

	// provider：同样按大小写区分，不能把 'WeChat' 与 'wechat' 当成同一个绑定。
	u3 := createUserWithRole(t, repo.RoleUser)
	created = append(created, u3.ID)
	u4 := createUserWithRole(t, repo.RoleUser)
	created = append(created, u4.ID)
	if _, err := oauth.CreateOAuth(ctx, u3.ID, "WeChat", "provider-case-openid"); err != nil {
		t.Fatalf("CreateOAuth(WeChat): %v", err)
	}
	if _, err := oauth.CreateOAuth(ctx, u4.ID, "wechat", "provider-case-openid"); err != nil {
		t.Fatalf("CreateOAuth(wechat): %v", err)
	}
	gotUser, err = oauth.GetUserByOAuth(ctx, "WeChat", "provider-case-openid")
	if err != nil || gotUser.ID != u3.ID {
		t.Fatalf("GetUserByOAuth(WeChat) = %+v, err = %v; want %v", gotUser, err, u3.ID)
	}
	gotUser, err = oauth.GetUserByOAuth(ctx, "wechat", "provider-case-openid")
	if err != nil || gotUser.ID != u4.ID {
		t.Fatalf("GetUserByOAuth(wechat) = %+v, err = %v; want %v", gotUser, err, u4.ID)
	}
}

// TestTodoCRUD 基本回归：CRUD、重复删除映射 ErrNotFound。
// 注意 todos.user_id 有外键约束，必须挂到真实用户。
func TestTodoCRUD(t *testing.T) {
	ctx := context.Background()

	u := createTestUser(t, "13800000004")

	todo, err := testStorage.Todos().Create(ctx, u.ID, "first")
	if err != nil {
		t.Fatalf("create todo: %v", err)
	}
	if _, err := testStorage.Todos().Update(ctx, todo.ID, u.ID, "first", true); err != nil {
		t.Fatalf("update todo: %v", err)
	}
	if err := testStorage.Todos().Delete(ctx, todo.ID, u.ID); err != nil {
		t.Fatalf("delete todo: %v", err)
	}
	if err := testStorage.Todos().Delete(ctx, todo.ID, u.ID); err != repo.ErrNotFound {
		t.Errorf("second delete err = %v, want ErrNotFound", err)
	}
}

// ── 用户：CAS / 列表 / 最后管理员 / 错误映射 ─────────────────────────────────

// TestUserRepo_UpdatePasswordIfUnchanged 固定 CAS 改密契约：expectedHash 匹配才写入；
// stale expected 与不存在的用户都返回 (false, nil)，不映射 ErrNotFound。
func TestUserRepo_UpdatePasswordIfUnchanged(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()

	oldHash := "old-hash"
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	u, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:        &phone,
		Email:        &email,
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
// 两个并发请求都以同一个旧 hash 为 expected，只能有一个写入成功。
func TestUserRepo_UpdatePasswordIfUnchanged_Concurrent(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()

	oldHash := "old-hash"
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	u, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:        &phone,
		Email:        &email,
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

func TestUserRepo_UpdatePasswordAndProfile(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()
	u := createTestUser(t, uniquePhone())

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

func TestUserRepo_DefaultStatusActive(t *testing.T) {
	u := createTestUser(t, uniquePhone())
	if u.Status != repo.StatusActive {
		t.Errorf("new user status = %q, want %q", u.Status, repo.StatusActive)
	}
}

func TestUserRepo_ListAndCount_KeywordAndStatusFilter(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()

	marker := uuid.NewString()[0:8]
	nick := "list-" + marker
	// 两个 active、一个 disabled，昵称含唯一 marker 便于过滤定位。
	for i := 0; i < 2; i++ {
		phone := uniquePhone()
		if _, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    &phone,
			Nickname: nick,
			Role:     repo.RoleUser,
		}); err != nil {
			t.Fatalf("create active user: %v", err)
		}
	}
	disabledPhone := uniquePhone()
	disabled, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    &disabledPhone,
		Nickname: nick,
		Role:     repo.RoleUser,
	})
	if err != nil {
		t.Fatalf("create user to disable: %v", err)
	}
	if _, err := users.UpdateStatus(ctx, disabled.ID, repo.StatusDisabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}

	total, err := users.Count(ctx, nick, "")
	if err != nil {
		t.Fatalf("Count(keyword): %v", err)
	}
	if total != 3 {
		t.Errorf("Count(keyword) = %d, want 3", total)
	}

	disabledTotal, err := users.Count(ctx, nick, repo.StatusDisabled)
	if err != nil {
		t.Fatalf("Count(keyword,disabled): %v", err)
	}
	if disabledTotal != 1 {
		t.Errorf("Count(keyword,disabled) = %d, want 1", disabledTotal)
	}

	// List 与 Count 必须给出同一个子集。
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
// 存混合大小写昵称、用小写关键字，Count/List 都必须命中。MySQL 靠列上的
// utf8mb4_unicode_ci，PG 侧靠 ILIKE；两边不能一个能搜到一个搜不到。
func TestUserRepo_ListAndCount_KeywordIsCaseInsensitive(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()

	marker := uuid.NewString()[0:8]
	nick := "LIST-" + strings.ToUpper(marker)
	phone := uniquePhone()
	created, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    &phone,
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

// TestUserRepo_LastAdminGuard 固定守卫边界：只拦截「降权/禁用唯一的 active admin」，
// 普通用户、已禁用账号一律放行。
func TestUserRepo_LastAdminGuard(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()

	// 让本用例的前半段处于「没有任何 active admin」状态；cleanup 会恢复原 admin。
	disableActiveAdmins(t, ctx)

	admin := createUserWithRole(t, repo.RoleAdmin)
	if _, err := users.UpdateRole(ctx, admin.ID, repo.RoleUser); !errors.Is(err, repo.ErrLastAdmin) {
		t.Errorf("demoting the last admin error = %v, want ErrLastAdmin", err)
	}
	if _, err := users.UpdateStatus(ctx, admin.ID, repo.StatusDisabled); !errors.Is(err, repo.ErrLastAdmin) {
		t.Errorf("disabling the last admin error = %v, want ErrLastAdmin", err)
	}

	// 目标不是 active admin 时不得被拦截。
	plain := createUserWithRole(t, repo.RoleUser)
	if _, err := users.UpdateStatus(ctx, plain.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling a normal user must not be blocked: %v", err)
	}
	promoted := createUserWithRole(t, repo.RoleUser)
	if _, err := users.UpdateRole(ctx, promoted.ID, repo.RoleAdmin); err != nil {
		t.Errorf("promoting a normal user must not be blocked: %v", err)
	}

	// 有两个 active admin 时，允许降权/禁用其中一个。
	if _, err := users.UpdateRole(ctx, promoted.ID, repo.RoleUser); err != nil {
		t.Errorf("demoting one of two admins should succeed: %v", err)
	}
	createUserWithRole(t, repo.RoleAdmin)
	if _, err := users.UpdateStatus(ctx, admin.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling one of two admins should succeed: %v", err)
	}

	if _, err := users.UpdateRole(ctx, uuid.New(), repo.RoleAdmin); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("UpdateRole(random) error = %v, want ErrNotFound", err)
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
	users := testStorage.Users()

	// 先清掉其他用例留下的 active admin，保证本轮只有 A/B 两个；cleanup 会恢复原 admin。
	disableActiveAdmins(t, ctx)

	a := createUserWithRole(t, repo.RoleAdmin)
	b := createUserWithRole(t, repo.RoleAdmin)

	blocker, err := testDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	rows, err := blocker.QueryContext(ctx,
		`SELECT id FROM users WHERE id IN (?, ?) ORDER BY id FOR UPDATE`,
		a.ID.String(), b.ID.String())
	if err != nil {
		_ = blocker.Rollback()
		t.Fatalf("block admin rows: %v", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			_ = blocker.Rollback()
			t.Fatalf("scan locked admin: %v", err)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = blocker.Rollback()
		t.Fatalf("iterate locked admins: %v", err)
	}
	_ = rows.Close()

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
	if err := blocker.Rollback(); err != nil {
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
	if err := testDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role='admin' AND status='active'`).Scan(&active); err != nil {
		t.Fatalf("count active admins: %v", err)
	}
	if active != 1 {
		t.Fatalf("active admins after concurrent demotions = %d, want 1", active)
	}
}

// TestUserRepo_LastAdminGuard_ConcurrentPromotionWhenEmpty 覆盖 REPEATABLE READ
// 下「零 active admin + 并发晋升」的 InnoDB gap-lock 死锁边界：两个事务的
// SELECT ... FOR UPDATE 都扫不到 active admin，却各留下 gap lock；随后各自把
// 普通用户改成 admin 时，插入索引项可能互相等待并触发 1213。
// 正确的实现必须让两个晋升都成功（Read Committed 避免 gap lock，或死锁后重试），
// 不能把其中一个作为 500 返回。
func TestUserRepo_LastAdminGuard_ConcurrentPromotionWhenEmpty(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	users := testStorage.Users()

	disableActiveAdmins(t, ctx)

	a := createUserWithRole(t, repo.RoleUser)
	b := createUserWithRole(t, repo.RoleUser)

	blocker, err := testDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	rows, err := blocker.QueryContext(ctx,
		`SELECT id FROM users WHERE id IN (?, ?) ORDER BY id FOR UPDATE`,
		a.ID.String(), b.ID.String())
	if err != nil {
		_ = blocker.Rollback()
		t.Fatalf("block target rows: %v", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			_ = blocker.Rollback()
			t.Fatalf("scan locked target: %v", err)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = blocker.Rollback()
		t.Fatalf("iterate locked targets: %v", err)
	}
	_ = rows.Close()

	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []uuid.UUID{a.ID, b.ID} {
		go func(id uuid.UUID) {
			<-start
			_, err := users.UpdateRole(ctx, id, repo.RoleAdmin)
			results <- err
		}(id)
	}
	close(start)

	// 两个事务都完成零结果 SELECT、停在目标行 UPDATE 上后再放行。
	waitForLockWaiters(t, ctx, 2)
	if err := blocker.Rollback(); err != nil {
		t.Fatalf("release blocker: %v", err)
	}

	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("concurrent promotion %d failed: %v", i, err)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for concurrent promotions: %v", ctx.Err())
		}
	}

	var active int
	if err := testDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role='admin' AND status='active'`).Scan(&active); err != nil {
		t.Fatalf("count active admins: %v", err)
	}
	if active != 2 {
		t.Fatalf("active admins after concurrent promotions = %d, want 2", active)
	}
}

func TestUserRepo_ErrorMapping(t *testing.T) {
	ctx := context.Background()
	users := testStorage.Users()

	if _, err := users.GetByID(ctx, uuid.New()); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetByID(random) error = %v, want ErrNotFound", err)
	}
	if _, err := testStorage.OAuth().GetOAuth(ctx, "error-mapping", uuid.NewString()); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetOAuth(random) error = %v, want ErrNotFound", err)
	}

	phone := uniquePhone()
	if _, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    &phone,
		Nickname: "first",
		Role:     repo.RoleUser,
	}); err != nil {
		t.Fatalf("first Create: %v", err)
	}
	if _, err := users.Create(ctx, &repo.CreateUserParams{
		Phone:    &phone,
		Nickname: "second",
		Role:     repo.RoleUser,
	}); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("duplicate phone error = %v, want ErrAlreadyExists", err)
	}
}

// ── OAuth 事务 ────────────────────────────────────────────────────────────────

func TestOAuthRepo_Duplicate_AlreadyExists(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, uniquePhone())
	oauth := testStorage.OAuth()

	openID := uuid.NewString()
	if _, err := oauth.CreateOAuth(ctx, u.ID, "google", openID); err != nil {
		t.Fatalf("first CreateOAuth: %v", err)
	}
	if _, err := oauth.CreateOAuth(ctx, u.ID, "google", openID); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("duplicate oauth error = %v, want ErrAlreadyExists", err)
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
	err := testStorage.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
		u, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    &phone,
			Email:    &email,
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

	got, err := testStorage.Users().GetByID(ctx, userID)
	if err != nil {
		t.Fatalf("GetByID after commit: %v", err)
	}
	if got.Email == nil || *got.Email != email {
		t.Errorf("committed user email = %v, want %q", got.Email, email)
	}
	if _, err := testStorage.Users().GetByPhone(ctx, phone); err != nil {
		t.Errorf("GetByPhone after commit: %v", err)
	}
	if _, err := testStorage.Users().GetByEmail(ctx, email); err != nil {
		t.Errorf("GetByEmail after commit: %v", err)
	}

	link, err := testStorage.OAuth().GetOAuth(ctx, provider, openID)
	if err != nil {
		t.Fatalf("GetOAuth after commit: %v", err)
	}
	if link.UserID != userID {
		t.Errorf("GetOAuth UserID = %v, want %v", link.UserID, userID)
	}
	byOAuth, err := testStorage.OAuth().GetUserByOAuth(ctx, provider, openID)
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

	err := testStorage.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
		u, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    &phone,
			Email:    &email,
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

	if _, err := testStorage.Users().GetByPhone(ctx, phone); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("user row survived rollback: GetByPhone err = %v", err)
	}
	if _, err := testStorage.Users().GetByEmail(ctx, email); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("user row survived rollback: GetByEmail err = %v", err)
	}
	if _, err := testStorage.OAuth().GetOAuth(ctx, provider, openID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("oauth row survived rollback: err = %v", err)
	}
}

// ── Todo 分页 ─────────────────────────────────────────────────────────────────

// TestTodoRepo_Pagination 固定分页行为：总数、页大小、页间不重不漏。
func TestTodoRepo_Pagination(t *testing.T) {
	ctx := context.Background()
	u := createTestUser(t, uniquePhone())
	todos := testStorage.Todos()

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

	if _, err := todos.GetByIDAndUserID(ctx, uuid.New(), u.ID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetByIDAndUserID(random) err = %v, want ErrNotFound", err)
	}
}
