//go:build integration

// 引擎细节断言（T3-7 自 internal/repo/mysql/store_integration_test.go 迁入）：
// 这些是共享 conformance 套件与 dbparity 刻意不覆盖的 MySQL 引擎侧承诺
// （包注释「排序规则、时间戳表示、CHECK 约束…仍留在各驱动包和 internal/dbparity」）。
// 手写实现删除后测试主体保留，统一跑在 bunstore 单实现上。
package mysqlharness_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
)

func createTestUser(t *testing.T, phone string) *repo.User {
	t.Helper()
	u, err := testBunStore.Users().Create(context.Background(), &repo.CreateUserParams{
		Phone:    &phone,
		Nickname: "it-user",
		Role:     "user",
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u
}

func createUserWithRole(t *testing.T, role string) *repo.User {
	t.Helper()
	phone := uniquePhone()
	u, err := testBunStore.Users().Create(context.Background(), &repo.CreateUserParams{
		Phone:    &phone,
		Nickname: "it-user",
		Role:     role,
	})
	if err != nil {
		t.Fatalf("create %s user: %v", role, err)
	}
	return u
}

// requireCheckViolation 断言 err 是 MySQL 3819（CHECK 约束拒绝）。
// 只断言 err != nil 会让「连接已关闭」这类无关错误蒙混过关。
func requireCheckViolation(t *testing.T, err error, op string) {
	t.Helper()
	var myErr *mysql.MySQLError
	if !errors.As(err, &myErr) || myErr.Number != 3819 {
		t.Errorf("%s err = %v, want MySQL 3819 (CHECK violation)", op, err)
	}
}

// TestTimestampsUseUTC 锁死时区漂移 bug：写入后回读的 CreatedAt 必须与 UTC
// 当前时间对齐（±2 分钟），不允许偏移服务器本地时区（历史 bug 为 +8h）。
func TestTimestampsUseUTC(t *testing.T) {
	u := createTestUser(t, uniquePhone())

	drift := time.Since(u.CreatedAt.UTC())
	if drift < -2*time.Minute || drift > 2*time.Minute {
		t.Errorf("created_at drift from now = %v (CreatedAt=%v, now=%v); want |drift| <= 2m",
			drift, u.CreatedAt, time.Now().UTC())
	}
	if u.CreatedAt.Location() != time.UTC {
		t.Errorf("created_at location = %v, want UTC", u.CreatedAt.Location())
	}
}

// TestCheckConstraints 锁死 CHECK 缺失 bug：非法 role/status 必须被拒绝（3819），
// 与 PG 侧 000001/000003 的约束语义一致。
func TestCheckConstraints(t *testing.T) {
	ctx := context.Background()

	u := createTestUser(t, uniquePhone())

	if _, err := testBunStore.Users().UpdateStatus(ctx, u.ID, "banned"); err != nil {
		requireCheckViolation(t, err, "UpdateStatus(banned)")
	} else {
		t.Error("UpdateStatus(banned) = nil, want CHECK violation")
	}
	if _, err := testBunStore.Users().UpdateRole(ctx, u.ID, "superuser"); err != nil {
		requireCheckViolation(t, err, "UpdateRole(superuser)")
	} else {
		t.Error("UpdateRole(superuser) = nil, want CHECK violation")
	}
	// 大小写变体不是合法枚举：000005 把 role/status 改成 utf8mb4_bin 后，
	// 旧 ci CHECK 会接受的 'ADMIN'/'ACTIVE' 必须被拒绝。
	if _, err := testBunStore.Users().UpdateRole(ctx, u.ID, "ADMIN"); err != nil {
		requireCheckViolation(t, err, "UpdateRole(ADMIN)")
	} else {
		t.Error("UpdateRole(ADMIN) = nil, want CHECK violation")
	}
	if _, err := testBunStore.Users().UpdateStatus(ctx, u.ID, "ACTIVE"); err != nil {
		requireCheckViolation(t, err, "UpdateStatus(ACTIVE)")
	} else {
		t.Error("UpdateStatus(ACTIVE) = nil, want CHECK violation")
	}

	// 合法值必须仍然可用
	if _, err := testBunStore.Users().UpdateStatus(ctx, u.ID, "disabled"); err != nil {
		t.Errorf("UpdateStatus(disabled): %v", err)
	}
	if _, err := testBunStore.Users().UpdateRole(ctx, u.ID, "admin"); err != nil {
		t.Errorf("UpdateRole(admin): %v", err)
	}
}

// TestIdentityCaseSensitivity 锁定 000005 的 bin 语义：password_hash 的 CAS 比较、
// open_id/provider 的等值与唯一键都必须区分大小写，否则 MySQL 的 ci 排序规则会让
// 大小写不同的 OAuth 身份互相覆盖，或让改密 CAS 命中错误的旧 hash。
func TestIdentityCaseSensitivity(t *testing.T) {
	ctx := context.Background()
	users := testBunStore.Users()
	oauth := testBunStore.OAuth()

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
