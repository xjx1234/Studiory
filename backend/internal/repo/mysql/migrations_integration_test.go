//go:build integration

package mysql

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
const goldenFile = "../../../pkg/strutil/testdata/phone_normalization_golden.tsv"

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
// 清空 users（级联子表；TRUNCATE 会因外键被拒）、删掉预检存储过程、版本表回 (head, clean)。
func resetSchemaState(t *testing.T, db *sql.DB, head uint) {
	t.Helper()
	if _, err := db.Exec(`DELETE FROM users`); err != nil {
		t.Fatalf("clear users: %v", err)
	}
	if _, err := db.Exec(`DROP PROCEDURE IF EXISTS tmp_assert_no_phone_collision`); err != nil {
		t.Fatalf("drop probe procedure: %v", err)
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

// decodeGolden 把样例表里的字面量 \t、\n 还原成控制字符（与 migration_upgrade_test.sh 同规则）。
func decodeGolden(s string) string {
	s = strings.ReplaceAll(s, `\t`, "\t")
	return strings.ReplaceAll(s, `\n`, "\n")
}

// TestPhoneCanonicalizationUpgradePath 验证 000002 的真实升级路径：
// 版本钉回 1 后写入脏号码再跑 up，断言清洗结果与黄金样例一致；
// 撞号时迁移必须中止并把版本表留在 dirty；force 重跑保持幂等。
func TestPhoneCanonicalizationUpgradePath(t *testing.T) {
	head, err := integration.LatestVersion(migrations.FS, "mysql")
	if err != nil {
		t.Fatalf("latest mysql migration version: %v", err)
	}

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
			forceVersion(t, db, 1)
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
		forceVersion(t, db, 1)
		insertPhone(t, db, "138-0013-8000")
		insertPhone(t, db, "+86 13800138000")

		err := applyToHead(t)
		if err == nil || !strings.Contains(err.Error(), "phone collision after normalization") {
			t.Fatalf("撞号时 up err = %v, want 包含 phone collision after normalization", err)
		}

		// golang-migrate 在 Run 前把目标版本置 dirty；失败后版本表应停在 (head, dirty)。
		var (
			version uint
			dirty   bool
		)
		if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
			t.Fatalf("read schema_migrations: %v", err)
		}
		if version != head || !dirty {
			t.Errorf("撞号中止后版本表 = (%d, dirty=%v), want (%d, dirty=true)", version, dirty, head)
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
