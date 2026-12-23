//go:build integration

package conformance

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

func testUserCreateAndGet(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	in := newUserParams(repo.RoleUser)
	in.Nickname = "alice"
	created := mustCreateUser(t, env, in)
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

	byPhone, err := users.GetByPhone(ctx, *in.Phone)
	if err != nil {
		t.Fatalf("GetByPhone: %v", err)
	}
	if byPhone.ID != created.ID {
		t.Errorf("GetByPhone ID = %v, want %v", byPhone.ID, created.ID)
	}

	byEmail, err := users.GetByEmail(ctx, *in.Email)
	if err != nil {
		t.Fatalf("GetByEmail: %v", err)
	}
	if byEmail.ID != created.ID {
		t.Errorf("GetByEmail ID = %v, want %v", byEmail.ID, created.ID)
	}
}

func testUserNotFoundMapping(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()
	missing := uuid.New()
	nickname := "nick"

	checks := []struct {
		name string
		err  error
	}{
		{"GetByID", func() error { _, err := users.GetByID(ctx, missing); return err }()},
		{"GetByPhone", func() error { _, err := users.GetByPhone(ctx, uniquePhone()); return err }()},
		{"GetByEmail", func() error {
			_, err := users.GetByEmail(ctx, uuid.NewString()+"@example.com")
			return err
		}()},
		{"UpdatePassword", func() error { _, err := users.UpdatePassword(ctx, missing, "hash"); return err }()},
		{"UpdateProfile", func() error { _, err := users.UpdateProfile(ctx, missing, &nickname, nil); return err }()},
		{"UpdateRole", func() error { _, err := users.UpdateRole(ctx, missing, repo.RoleAdmin); return err }()},
		{"UpdateStatus", func() error { _, err := users.UpdateStatus(ctx, missing, repo.StatusActive); return err }()},
	}
	for _, check := range checks {
		if !errors.Is(check.err, repo.ErrNotFound) {
			t.Errorf("%s(random) error = %v, want ErrNotFound", check.name, check.err)
		}
	}
}

func testUserDuplicatePhone(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	phone := uniquePhone()
	first := newUserParams(repo.RoleUser)
	first.Phone = &phone
	mustCreateUser(t, env, first)

	second := newUserParams(repo.RoleUser)
	second.Phone = &phone
	if _, err := users.Create(ctx, second); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("duplicate phone error = %v, want ErrAlreadyExists", err)
	}
}

func testUserEmailCaseInsensitiveUnique(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	email := uuid.NewString() + "@example.com"
	first := newUserParams(repo.RoleUser)
	first.Email = &email
	first.Nickname = "first"
	mustCreateUser(t, env, first)

	upper := strings.ToUpper(email)
	second := newUserParams(repo.RoleUser)
	second.Email = &upper
	second.Nickname = "second"
	if _, err := users.Create(ctx, second); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("case-variant email error = %v, want ErrAlreadyExists", err)
	}

	got, err := users.GetByEmail(ctx, upper)
	if err != nil {
		t.Fatalf("GetByEmail(upper of stored lower): %v", err)
	}
	if got.Nickname != "first" {
		t.Errorf("GetByEmail(upper of stored lower) nickname = %q, want first", got.Nickname)
	}

	mixed := "Mixed-" + uuid.NewString() + "@Example.com"
	third := newUserParams(repo.RoleUser)
	third.Email = &mixed
	third.Nickname = "mixed"
	created := mustCreateUser(t, env, third)

	got, err = users.GetByEmail(ctx, strings.ToLower(mixed))
	if err != nil {
		t.Fatalf("GetByEmail(lower of stored mixed): %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("GetByEmail(lower of stored mixed) ID = %v, want %v", got.ID, created.ID)
	}
}

func testUserDefaultStatusActive(t *testing.T, env Env) {
	u := createUser(t, env, repo.RoleUser)
	if u.Status != repo.StatusActive {
		t.Errorf("new user status = %q, want %q", u.Status, repo.StatusActive)
	}
}

func testUserUpdateRoleAndStatus(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()
	u := createUser(t, env, repo.RoleUser)

	roleChange, err := users.UpdateRole(ctx, u.ID, repo.RoleAdmin)
	if err != nil {
		t.Fatalf("UpdateRole: %v", err)
	}
	if roleChange.Before.Role != repo.RoleUser || roleChange.After.Role != repo.RoleAdmin {
		t.Errorf("role change = %q -> %q, want user -> admin", roleChange.Before.Role, roleChange.After.Role)
	}
	if roleChange.Before.ID != u.ID || roleChange.After.ID != u.ID {
		t.Errorf("role change ids = %v/%v, want %v", roleChange.Before.ID, roleChange.After.ID, u.ID)
	}

	// 保留第二个 active admin，避免禁用 u 时命中最后管理员守卫。
	createUser(t, env, repo.RoleAdmin)

	statusChange, err := users.UpdateStatus(ctx, u.ID, repo.StatusDisabled)
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if statusChange.Before.Status != repo.StatusActive || statusChange.After.Status != repo.StatusDisabled {
		t.Errorf("status change = %q -> %q, want active -> disabled", statusChange.Before.Status, statusChange.After.Status)
	}

	if _, err := users.UpdateRole(ctx, uuid.New(), repo.RoleAdmin); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("UpdateRole(random) error = %v, want ErrNotFound", err)
	}
	if _, err := users.UpdateStatus(ctx, uuid.New(), repo.StatusActive); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("UpdateStatus(random) error = %v, want ErrNotFound", err)
	}
}

// testUserListAndCount 覆盖模糊关键字、状态过滤以及相同创建时间跨页的稳定排序。
func testUserListAndCount(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	marker := "konf" + uuid.NewString()[0:8]
	nick := "list-" + marker
	tied := make([]uuid.UUID, 0, 5)
	for i := 0; i < 5; i++ {
		in := newUserParams(repo.RoleUser)
		in.Nickname = nick
		tied = append(tied, mustCreateUser(t, env, in).ID)
	}
	if _, err := env.DB.ExecContext(ctx, `UPDATE users SET created_at = '2020-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}

	disabledIn := newUserParams(repo.RoleUser)
	disabledIn.Nickname = nick
	disabled := mustCreateUser(t, env, disabledIn)
	if _, err := users.UpdateStatus(ctx, disabled.ID, repo.StatusDisabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}

	total, err := users.Count(ctx, marker, "")
	if err != nil {
		t.Fatalf("Count(keyword): %v", err)
	}
	if total != 6 {
		t.Errorf("Count(keyword) = %d, want 6", total)
	}

	disabledTotal, err := users.Count(ctx, marker, repo.StatusDisabled)
	if err != nil {
		t.Fatalf("Count(keyword,disabled): %v", err)
	}
	if disabledTotal != 1 {
		t.Errorf("Count(keyword,disabled) = %d, want 1", disabledTotal)
	}

	disabledList, err := users.List(ctx, &repo.ListUsersParams{
		Keyword: marker, Status: repo.StatusDisabled, Limit: 10,
	})
	if err != nil {
		t.Fatalf("List(keyword,disabled): %v", err)
	}
	if len(disabledList) != 1 || disabledList[0].ID != disabled.ID {
		t.Errorf("List(keyword,disabled) = %+v, want only %v", disabledList, disabled.ID)
	}

	// disabled 创建较晚，应在排好序的五个同刻用户之前。
	sortIDsDesc(tied)
	want := append([]uuid.UUID{disabled.ID}, tied...)
	var got []uuid.UUID
	for _, offset := range []int32{0, 2, 4} {
		list, err := users.List(ctx, &repo.ListUsersParams{Keyword: marker, Limit: 2, Offset: offset})
		if err != nil || len(list) != 2 {
			t.Fatalf("List(offset=%d) len=%d, err=%v; want 2", offset, len(list), err)
		}
		for _, u := range list {
			got = append(got, u.ID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pagination order = %v, want %v (created_at DESC, id DESC)", got, want)
	}

	// 同刻数据跨页，过滤条件和游标必须一起生效。每页多取一条作为 has-more 判断。
	var after *repo.UserListPosition
	got = nil
	for i := 0; i < 3; i++ {
		rows, err := users.List(ctx, &repo.ListUsersParams{Keyword: marker, Status: repo.StatusActive, Limit: 3, After: after})
		if err != nil || len(rows) != min(3, 5-2*i) {
			t.Fatalf("cursor page %d: len=%d err=%v", i, len(rows), err)
		}
		rows = rows[:min(2, len(rows))]
		for _, u := range rows {
			got = append(got, u.ID)
		}
		last := rows[len(rows)-1]
		after = &repo.UserListPosition{ID: last.ID, CreatedAt: last.CreatedAt}
	}
	if !slices.Equal(got, tied) {
		t.Fatalf("cursor order = %v, want %v", got, tied)
	}
	tail, err := users.List(ctx, &repo.ListUsersParams{Limit: 2, After: after})
	if err != nil || len(tail) != 0 {
		t.Fatalf("cursor past end: %v err=%v", tail, err)
	}
}

func testUserListKeywordCaseInsensitive(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	marker := "konf" + uuid.NewString()[0:8]
	nick := "LIST-" + strings.ToUpper(marker)
	in := newUserParams(repo.RoleUser)
	in.Nickname = nick
	created := mustCreateUser(t, env, in)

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

func testUserUpdatePasswordAndProfile(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()
	u := createUser(t, env, repo.RoleUser)

	updated, err := users.UpdatePassword(ctx, u.ID, "new-hash")
	if err != nil {
		t.Fatalf("UpdatePassword: %v", err)
	}
	if updated.PasswordHash == nil || *updated.PasswordHash != "new-hash" {
		t.Errorf("password not updated: %+v", updated.PasswordHash)
	}

	nick, avatar := "bob", "https://example.com/avatar.png"
	profile, err := users.UpdateProfile(ctx, u.ID, &nick, &avatar)
	if err != nil || profile.Nickname != nick || profile.Avatar != avatar {
		t.Fatalf("update both fields: profile=%+v err=%v", profile, err)
	}
	empty := ""
	profile, err = users.UpdateProfile(ctx, u.ID, nil, &empty)
	if err != nil || profile.Nickname != nick || profile.Avatar != "" {
		t.Fatalf("clear only avatar: profile=%+v err=%v", profile, err)
	}
	unchanged, err := users.UpdateProfile(ctx, u.ID, nil, nil)
	if err != nil || unchanged.Nickname != nick || unchanged.Avatar != "" || !unchanged.UpdatedAt.Equal(profile.UpdatedAt) {
		t.Fatalf("empty patch changed profile: profile=%+v err=%v", unchanged, err)
	}
}

// 两个更新都在同一行锁上排队后才释放，最终结果不应取决于谁先写入。
func testUserProfileConcurrentPatch(t *testing.T, env Env) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	u := createUser(t, env, repo.RoleUser)
	users := env.Storage.Users()
	// 两套 harness 的锁夹具都接收两个 ID；同一个 ID 只锁一行。
	release, err := env.BlockUsers(ctx, u.ID, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	nick, avatar := "changed", "https://example.com/new.png"
	results := make(chan error, 2)
	patch := func(n, a *string) {
		_, err := users.UpdateProfile(ctx, u.ID, n, a)
		results <- err
	}
	go patch(&nick, nil)
	go patch(nil, &avatar)
	if err := env.WaitForLockWaiters(ctx, 2); err != nil {
		_ = release()
		drainResults(results, 2)
		t.Fatalf("wait for both profile updates: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release profile lock: %v", err)
	}
	for _, err := range collectResults(t, ctx, results, 2) {
		if err != nil {
			t.Fatalf("patch profile: %v", err)
		}
	}
	got, err := users.GetByID(ctx, u.ID)
	if err != nil || got.Nickname != nick || got.Avatar != avatar {
		t.Fatalf("concurrent patches lost data: profile=%+v err=%v", got, err)
	}
}

// testUserPasswordCAS 固定 compare-and-swap 契约：expected hash 过期或用户不存在
// 都返回 (false, nil)，调用方只关心是否抢到写权。
func testUserPasswordCAS(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	oldHash := "old-hash"
	in := newUserParams(repo.RoleUser)
	in.PasswordHash = &oldHash
	in.Nickname = "cas-user"
	u := mustCreateUser(t, env, in)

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

	ok, err = users.UpdatePasswordIfUnchanged(ctx, uuid.New(), oldHash, "other-hash")
	if err != nil {
		t.Fatalf("CAS(missing): %v", err)
	}
	if ok {
		t.Error("CAS(missing) = true, want false")
	}
}

func testUserPasswordCASConcurrent(t *testing.T, env Env) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	users := env.Storage.Users()

	oldHash := "old-hash"
	in := newUserParams(repo.RoleUser)
	in.PasswordHash = &oldHash
	in.Nickname = "cas-race"
	u := mustCreateUser(t, env, in)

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

// testUserLastAdminGuard 固定守卫边界：只拦截“降权/禁用唯一的 active admin”。
// 每个 subtest 从空库开始，因此这里不需要清理历史 active admin。
func testUserLastAdminGuard(t *testing.T, env Env) {
	ctx := context.Background()
	users := env.Storage.Users()

	// 零 active admin 时禁用普通用户也不得被误拦（历史回归点）。
	noAdmin := createUser(t, env, repo.RoleUser)
	if _, err := users.UpdateStatus(ctx, noAdmin.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling a normal user with no active admins must not be blocked: %v", err)
	}

	admin := createUser(t, env, repo.RoleAdmin)
	if _, err := users.UpdateRole(ctx, admin.ID, repo.RoleUser); !errors.Is(err, repo.ErrLastAdmin) {
		t.Errorf("demoting the last admin error = %v, want ErrLastAdmin", err)
	}
	if _, err := users.UpdateStatus(ctx, admin.ID, repo.StatusDisabled); !errors.Is(err, repo.ErrLastAdmin) {
		t.Errorf("disabling the last admin error = %v, want ErrLastAdmin", err)
	}

	// 目标不是 active admin 时不得被拦截。
	plain := createUser(t, env, repo.RoleUser)
	if _, err := users.UpdateStatus(ctx, plain.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling a normal user must not be blocked: %v", err)
	}
	promoted := createUser(t, env, repo.RoleUser)
	if _, err := users.UpdateRole(ctx, promoted.ID, repo.RoleAdmin); err != nil {
		t.Errorf("promoting a normal user must not be blocked: %v", err)
	}

	// 有两个 active admin 时，允许降权/禁用其中一个。
	if _, err := users.UpdateRole(ctx, promoted.ID, repo.RoleUser); err != nil {
		t.Errorf("demoting one of two admins should succeed: %v", err)
	}
	createUser(t, env, repo.RoleAdmin)
	if _, err := users.UpdateStatus(ctx, admin.ID, repo.StatusDisabled); err != nil {
		t.Errorf("disabling one of two admins should succeed: %v", err)
	}

	if _, err := users.UpdateRole(ctx, uuid.New(), repo.RoleAdmin); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("UpdateRole(random) error = %v, want ErrNotFound", err)
	}
}

// testUserLastAdminGuardConcurrent 复现跨行写偏斜：两个管理员互相降权。
// 第三条事务先锁住两个目标行，把两个守卫事务卡在“已读快照、尚未写入”的位置；
// 正确的实现只能让一个成功。
func testUserLastAdminGuardConcurrent(t *testing.T, env Env) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	users := env.Storage.Users()

	a := createUser(t, env, repo.RoleAdmin)
	b := createUser(t, env, repo.RoleAdmin)

	release, err := env.BlockUsers(ctx, a.ID, b.ID)
	if err != nil {
		t.Fatalf("block admin rows: %v", err)
	}
	defer func() { _ = release() }()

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

	if err := env.WaitForLockWaiters(ctx, 2); err != nil {
		_ = release()
		drainResults(results, 2)
		t.Fatalf("wait for lock waiters: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release blocker: %v", err)
	}

	success, lastAdmin := 0, 0
	for _, err := range collectResults(t, ctx, results, 2) {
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
	if active := countActiveAdmins(t, ctx, env); active != 1 {
		t.Fatalf("active admins after concurrent demotions = %d, want 1", active)
	}
}

// testUserLastAdminConcurrentPromotionWhenEmpty 覆盖 MySQL REPEATABLE READ 的
// gap-lock 边界：零 active admin 时两个并发晋升都必须成功，不能把一个作为
// 死锁/500 返回。同一断言在 PG 上也成立，可同时约束 bun 在两个引擎上的行为。
func testUserLastAdminConcurrentPromotionWhenEmpty(t *testing.T, env Env) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	users := env.Storage.Users()

	a := createUser(t, env, repo.RoleUser)
	b := createUser(t, env, repo.RoleUser)

	release, err := env.BlockUsers(ctx, a.ID, b.ID)
	if err != nil {
		t.Fatalf("block target rows: %v", err)
	}
	defer func() { _ = release() }()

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

	if err := env.WaitForLockWaiters(ctx, 2); err != nil {
		_ = release()
		drainResults(results, 2)
		t.Fatalf("wait for lock waiters: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release blocker: %v", err)
	}

	for _, err := range collectResults(t, ctx, results, 2) {
		if err != nil {
			t.Fatalf("concurrent promotion failed: %v", err)
		}
	}
	if active := countActiveAdmins(t, ctx, env); active != 2 {
		t.Fatalf("active admins after concurrent promotions = %d, want 2", active)
	}
}
