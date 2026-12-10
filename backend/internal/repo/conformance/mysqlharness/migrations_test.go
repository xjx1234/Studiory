//go:build integration

// 迁移升级回放（T3-7 自 internal/repo/mysql 迁入）：版本钉回旧版、写入脏数据、
// 跑真实 up 到 HEAD，断言清洗结果与黄金样例一致、撞号中止留在 dirty、force 重跑幂等；
// 另验证 000005 在部分 DROP CHECK 后中断的幂等重跑。
//
// 注意：用例中途 t.Fatalf 会把共享库留在 dirty/半迁移状态；每个用例开头的
// forceVersion 能自愈，但一次失败后的后续失败不可独立解读——先修首个失败。
package mysqlharness_test

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"backend/internal/testutil/integration"
	"backend/migrations"

	"github.com/google/uuid"
)

// goldenFile 与 Go(strutil.NormalizePhone)、PG 000007 共用同一份样例表：
// 任何一侧口径漂移都会在对应测试里变红。
const goldenFile = "../../../../pkg/strutil/testdata/phone_normalization_golden.tsv"

// openProbeConn 打开一条与迁移同款（multiStatements）的连接，供测试直连读写。
func openProbeConn(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", testMigrationDSN)
	if err != nil {
		t.Fatalf("open probe connection: %v", err)
	}
	return db
}

// applyToHead 用生产 runner 把迁移应用到 HEAD；成功时 helper 已断言版本表等于最新版本。
func applyToHead(t *testing.T) error {
	t.Helper()
	db, err := sql.Open("mysql", testMigrationDSN)
	if err != nil {
		t.Fatalf("open migration connection: %v", err)
	}
	return integration.ApplyMigrations(db, "mysql", migrations.FS, "mysql")
}

// forceVersion 等价于 migrate CLI 的 force：直接把版本表钉到指定版本。
func forceVersion(t *testing.T, db *sql.DB, version uint) {
	t.Helper()
	if _, err := db.Exec(`UPDATE schema_migrations SET version = ?, dirty = 0`, version); err != nil {
		t.Fatalf("force version %d: %v", version, err)
	}
}

// resetSchemaState 把共享库恢复到干净的 HEAD 状态，避免影响同包其他用例：
// 清空 users（级联子表；TRUNCATE 会因外键被拒）、删掉各迁移的预检存储过程、
// 版本表回 (head, clean)。
func resetSchemaState(t *testing.T, db *sql.DB, head uint) {
	t.Helper()
	if _, err := db.Exec(`DELETE FROM users`); err != nil {
		t.Fatalf("clear users: %v", err)
	}
	for _, proc := range []string{"tmp_assert_no_phone_collision", "tmp_assert_no_email_collision", "tmp_assert_identity_enum_lowercase"} {
		if _, err := db.Exec(`DROP PROCEDURE IF EXISTS ` + proc); err != nil {
			t.Fatalf("drop probe procedure %s: %v", proc, err)
		}
	}
	forceVersion(t, db, head)
}

func insertPhone(t *testing.T, db *sql.DB, raw string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO users (id, phone) VALUES (?, ?)`, id, raw); err != nil {
		t.Fatalf("insert phone %q: %v", raw, err)
	}
	return id
}

func phoneOf(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var phone string
	if err := db.QueryRow(`SELECT phone FROM users WHERE id = ?`, id).Scan(&phone); err != nil {
		t.Fatalf("select phone: %v", err)
	}
	return phone
}

func insertEmail(t *testing.T, db *sql.DB, raw string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES (?, ?)`, id, raw); err != nil {
		t.Fatalf("insert email %q: %v", raw, err)
	}
	return id
}

func emailOf(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var email string
	if err := db.QueryRow(`SELECT email FROM users WHERE id = ?`, id).Scan(&email); err != nil {
		t.Fatalf("select email: %v", err)
	}
	return email
}

// decodeGolden 把样例表里的字面量转义（\t、\n、\s）还原成实际字符
// （与 strutil_test.unescapeGoldenField 同规则）。
func decodeGolden(s string) string {
	s = strings.ReplaceAll(s, `\t`, "\t")
	s = strings.ReplaceAll(s, `\n`, "\n")
	return strings.ReplaceAll(s, `\s`, " ")
}

// TestPhoneCanonicalizationUpgradePath 验证 000002 的真实升级路径：
// 版本钉回 1 后写入脏号码再跑 up，断言清洗结果与黄金样例一致；
// 撞号时迁移必须中止并把版本表留在 dirty；force 重跑保持幂等。
func TestPhoneCanonicalizationUpgradePath(t *testing.T) {
	head, err := integration.LatestVersion(migrations.FS, "mysql")
	if err != nil {
		t.Fatalf("latest mysql migration version: %v", err)
	}

	// 1 = 000002 的前一版；2 = 手机清洗迁移（也是撞号中止时失败的那一版）。
	const (
		beforePhoneMigration  = 1
		phoneCleanupMigration = 2
	)

	db := openProbeConn(t)
	t.Cleanup(func() {
		resetSchemaState(t, db, head)
		_ = db.Close()
	})

	t.Run("GoldenSamples", func(t *testing.T) {
		raw, err := os.ReadFile(goldenFile)
		if err != nil {
			t.Fatalf("read golden table: %v", err)
		}

		cases := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) != 2 {
				t.Fatalf("黄金表行格式错误（期望 input<TAB>expected）: %q", line)
			}
			in, want := decodeGolden(parts[0]), decodeGolden(parts[1])
			if in == "(empty)" {
				in = ""
			}
			if want == "(empty)" {
				want = ""
			}
			cases++

			if _, err := db.Exec(`DELETE FROM users`); err != nil {
				t.Fatalf("clear users: %v", err)
			}
			forceVersion(t, db, beforePhoneMigration)
			id := insertPhone(t, db, in)
			if err := applyToHead(t); err != nil {
				t.Fatalf("upgrade 1->HEAD with %q: %v", in, err)
			}
			if got := phoneOf(t, db, id); got != want {
				t.Errorf("000002 对 %q 清洗 = %q, want %q", in, got, want)
			}
		}
		if cases == 0 {
			t.Fatal("黄金样例为空")
		}
	})

	t.Run("CollisionAbortsWithDirtyVersion", func(t *testing.T) {
		if _, err := db.Exec(`DELETE FROM users`); err != nil {
			t.Fatalf("clear users: %v", err)
		}
		forceVersion(t, db, beforePhoneMigration)
		insertPhone(t, db, "138-0013-8000")
		insertPhone(t, db, "+86 13800138000")

		err := applyToHead(t)
		if err == nil || !strings.Contains(err.Error(), "phone collision after normalization") {
			t.Fatalf("撞号时 up err = %v, want 包含 phone collision after normalization", err)
		}

		// golang-migrate 在 Run 前把「即将执行的那一版」置 dirty；000002 撞号时
		// 后续版本根本不会开始，版本表停在 (2, dirty=true)，不是 head。
		var (
			version uint
			dirty   bool
		)
		if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
			t.Fatalf("read schema_migrations: %v", err)
		}
		if version != phoneCleanupMigration || !dirty {
			t.Errorf("撞号中止后版本表 = (%d, dirty=%v), want (%d, dirty=true)", version, dirty, phoneCleanupMigration)
		}
	})

	t.Run("RerunAfterForceIsIdempotent", func(t *testing.T) {
		if _, err := db.Exec(`DELETE FROM users`); err != nil {
			t.Fatalf("clear users: %v", err)
		}
		forceVersion(t, db, 1)
		id := insertPhone(t, db, "138-0013-8000")
		if err := applyToHead(t); err != nil {
			t.Fatalf("first upgrade: %v", err)
		}

		// 等价于 migration_upgrade_test.sh 的 force → up：重跑不得改变已清洗的数据。
		forceVersion(t, db, 1)
		if err := applyToHead(t); err != nil {
			t.Fatalf("second upgrade: %v", err)
		}
		if got := phoneOf(t, db, id); got != "13800138000" {
			t.Errorf("重跑后 phone = %q, want 13800138000", got)
		}
	})
}

// goldenEmailFile 与 Go(strutil.NormalizeEmail) 共用同一份样例表：
// 口径同 PG 000005 的 lower(btrim(email))。
const goldenEmailFile = "../../../../pkg/strutil/testdata/email_normalization_golden.tsv"

// TestEmailCanonicalizationUpgradePath 验证 000003 的真实升级路径：
// 版本钉回 2 后写入脏邮箱再跑 up，断言清洗结果与黄金样例一致；
// 撞号时迁移必须中止并把版本表留在 dirty；force 重跑保持幂等。
func TestEmailCanonicalizationUpgradePath(t *testing.T) {
	head, err := integration.LatestVersion(migrations.FS, "mysql")
	if err != nil {
		t.Fatalf("latest mysql migration version: %v", err)
	}

	db := openProbeConn(t)
	t.Cleanup(func() {
		resetSchemaState(t, db, head)
		_ = db.Close()
	})

	// 2 = 000003 的前一个版本；3 = 邮箱清洗迁移（也是撞号中止时失败的那一版）。
	// 后续版本不触碰 email，回放到 HEAD 的断言依然成立。
	const (
		beforeEmailMigration  = 2
		emailCleanupMigration = 3
	)

	t.Run("GoldenSamples", func(t *testing.T) {
		raw, err := os.ReadFile(goldenEmailFile)
		if err != nil {
			t.Fatalf("read golden table: %v", err)
		}

		cases := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) != 2 {
				t.Fatalf("黄金表行格式错误（期望 input<TAB>expected）: %q", line)
			}
			in, want := decodeGolden(parts[0]), decodeGolden(parts[1])
			if in == "(empty)" {
				in = ""
			}
			if want == "(empty)" {
				want = ""
			}
			cases++

			if _, err := db.Exec(`DELETE FROM users`); err != nil {
				t.Fatalf("clear users: %v", err)
			}
			forceVersion(t, db, beforeEmailMigration)
			id := insertEmail(t, db, in)
			if err := applyToHead(t); err != nil {
				t.Fatalf("upgrade %d->HEAD with %q: %v", beforeEmailMigration, in, err)
			}
			if got := emailOf(t, db, id); got != want {
				t.Errorf("000003 对 %q 清洗 = %q, want %q", in, got, want)
			}
		}
		if cases == 0 {
			t.Fatal("黄金样例为空")
		}
	})

	t.Run("CollisionAbortsWithDirtyVersion", func(t *testing.T) {
		if _, err := db.Exec(`DELETE FROM users`); err != nil {
			t.Fatalf("clear users: %v", err)
		}
		forceVersion(t, db, beforeEmailMigration)
		// 行首空格在 utf8mb4_unicode_ci（PAD SPACE）下仍是不同值，两行可共存；
		// 清洗后落到同一标识，必须中止并指出冲突。
		insertEmail(t, db, "Alice@Example.com")
		insertEmail(t, db, " Alice@example.com")

		err := applyToHead(t)
		if err == nil || !strings.Contains(err.Error(), "email collision after normalization") {
			t.Fatalf("撞号时 up err = %v, want 包含 email collision after normalization", err)
		}

		// golang-migrate 在 Run 前把「即将执行的那一版」置 dirty；000003 撞号时
		// 版本表停在 (3, dirty=true)。不写 head：将来新增迁移时失败点不会跟着漂。
		var (
			version uint
			dirty   bool
		)
		if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
			t.Fatalf("read schema_migrations: %v", err)
		}
		if version != emailCleanupMigration || !dirty {
			t.Errorf("撞号中止后版本表 = (%d, dirty=%v), want (%d, dirty=true)", version, dirty, emailCleanupMigration)
		}
	})

	t.Run("RerunAfterForceIsIdempotent", func(t *testing.T) {
		if _, err := db.Exec(`DELETE FROM users`); err != nil {
			t.Fatalf("clear users: %v", err)
		}
		forceVersion(t, db, beforeEmailMigration)
		id := insertEmail(t, db, " Alice@Example.COM ")
		if err := applyToHead(t); err != nil {
			t.Fatalf("first upgrade: %v", err)
		}
		if got := emailOf(t, db, id); got != "alice@example.com" {
			t.Fatalf("清洗后 email = %q, want alice@example.com", got)
		}

		forceVersion(t, db, beforeEmailMigration)
		if err := applyToHead(t); err != nil {
			t.Fatalf("second upgrade: %v", err)
		}
		if got := emailOf(t, db, id); got != "alice@example.com" {
			t.Errorf("重跑后 email = %q, want alice@example.com", got)
		}
	})
}

// TestIdentityCollationPartialCheckDropIsIdempotent 模拟 000005 在「已删掉一个
// CHECK、还没重建」时中断后的重跑：MySQL 多语句迁移不是事务性的，重跑必须按
// information_schema 跳过已缺失的约束，继续完成 MODIFY 与重建，而不是再次卡在
// DROP CHECK 上。
func TestIdentityCollationPartialCheckDropIsIdempotent(t *testing.T) {
	head, err := integration.LatestVersion(migrations.FS, "mysql")
	if err != nil {
		t.Fatalf("latest mysql migration version: %v", err)
	}

	db := openProbeConn(t)
	t.Cleanup(func() {
		resetSchemaState(t, db, head)
		_ = db.Close()
	})

	// 4 = 000005 的前一版。
	const beforeIdentityCollation = 4

	if _, err := db.Exec(`DELETE FROM users`); err != nil {
		t.Fatalf("clear users: %v", err)
	}
	forceVersion(t, db, beforeIdentityCollation)
	if _, err := db.Exec(`ALTER TABLE users DROP CHECK chk_users_role`); err != nil {
		t.Fatalf("simulate partial check drop: %v", err)
	}
	if err := applyToHead(t); err != nil {
		t.Fatalf("rerun 000005 after partial check drop: %v", err)
	}

	for _, name := range []string{"chk_users_role", "chk_users_status"} {
		var n int
		if err := db.QueryRow(`
			SELECT COUNT(*)
			  FROM information_schema.table_constraints
			 WHERE table_schema = DATABASE()
			   AND table_name = 'users'
			   AND constraint_name = ?
			   AND constraint_type = 'CHECK'`, name).Scan(&n); err != nil {
			t.Fatalf("read constraint %s: %v", name, err)
		}
		if n != 1 {
			t.Errorf("constraint %s count = %d, want 1", name, n)
		}
	}
}
