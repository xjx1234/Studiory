//go:build integration

// 行为断言：同一场景分别在 PG 与 MySQL 上执行，逐项比对结果。
//
// 结构对齐（TestSchemaParity）证明不了行为同义。最典型的反例就是邮箱清洗：
// PG 000005 早把存量数据按 lower(btrim()) 洗干净，MySQL 侧直到 000003 才补上；
// 这期间结构比对一直是绿的，但同一条脏数据在两种驱动下的登录/查重行为可以不同。
// 所以这里刻意不测「服务层归一后的写入」——两侧共用同一份 Go 代码，本来就一致；
// 而是直接对数据库执行同一场景，把引擎各自的行为摆在一起看。
//
// 场景分两类：
//   - HEAD 上的行为：邮箱大小写变体的查重、删除用户时 FK 的级联/置空；
//   - 升级回放：新库先迁到修复迁移之前的版本、写入存量脏数据、再续跑 Up 到
//     HEAD，然后用归一化口径查询——验证「老库升级之后」两侧结论一致；
//     脏数据清洗后撞号时，两侧都必须中止而不是静默合并。
package dbparity

import (
	"database/sql"
	"net/url"
	"testing"

	"backend/internal/testutil/integration"
	"backend/migrations"

	drivermysql "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// resetData 清空业务表（结构不动），避免用例之间数据串扰。
// 先删子表再删 users，不依赖级联顺序。
func resetData(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM admin_audit_logs`,
		`DELETE FROM todos`,
		`DELETE FROM user_oauth`,
		`DELETE FROM users`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("reset via %q: %v", q, err)
		}
	}
}

func countRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("count via %q: %v", query, err)
	}
	return n
}

// TestEmailCaseVariantUniqueness：同一邮箱的大小写变体不能注册出两个账号。
// PG 靠 000005 的 lower(email) 表达式唯一索引，MySQL 靠 utf8mb4_unicode_ci，
// 机制不同，但必须给同一个答案。第三条插入防「全部拒绝也算对齐」的假阳性。
func TestEmailCaseVariantUniqueness(t *testing.T) {
	type outcome struct {
		FirstOK        bool
		SecondRejected bool
		ThirdOK        bool
	}

	run := func(t *testing.T, db *sql.DB) outcome {
		t.Helper()
		resetData(t, db)

		insert := func(id, email string) bool {
			_, err := db.Exec(`INSERT INTO users (id, email) VALUES ('` + id + `', '` + email + `')`)
			return err == nil
		}

		return outcome{
			FirstOK: insert("00000000-0000-4000-8000-00000000f001", "alice@example.com"),
			// 大小写变体：PG 命中 lower(email) 唯一索引，MySQL 命中 ci 排序规则。
			SecondRejected: !insert("00000000-0000-4000-8000-00000000f002", "Alice@Example.com"),
			ThirdOK:        insert("00000000-0000-4000-8000-00000000f003", "bob@example.com"),
		}
	}

	want := outcome{FirstOK: true, SecondRejected: true, ThirdOK: true}
	pg := run(t, openPG(t))
	my := run(t, openMySQL(t))

	if pg != want {
		t.Errorf("postgres: outcome = %+v, want %+v", pg, want)
	}
	if my != want {
		t.Errorf("mysql: outcome = %+v, want %+v", my, want)
	}
	if pg != my {
		t.Errorf("engines disagree: postgres=%+v mysql=%+v", pg, my)
	}
}

// TestIdentityFieldsAreCaseSensitive：password_hash、open_id/provider、role/status
// 在两侧都必须是大小写敏感的。MySQL 000005 之前这些列随表默认值使用
// utf8mb4_unicode_ci，会出现「CAS 命中错误旧 hash」「大小写不同的 OAuth 身份互相
// 覆盖」「CHECK 接受 'ADMIN'/'ACTIVE'」三类与 PG 不一致的行为；这里直接对数据库
// 写入，绕开服务层的归一化，才能把引擎自身的语义摆在同一个测试里。
func TestIdentityFieldsAreCaseSensitive(t *testing.T) {
	type outcome struct {
		HashLowerHits       int
		HashExactHits       int
		OAuthBothInserted   bool
		RoleUpperRejected   bool
		StatusUpperRejected bool
	}

	run := func(t *testing.T, db *sql.DB) outcome {
		t.Helper()
		resetData(t, db)

		const userID = "00000000-0000-4000-8000-00000000a001"
		if _, err := db.Exec(`INSERT INTO users (id, password_hash) VALUES ('` + userID + `', 'AbC-Hash')`); err != nil {
			t.Fatalf("insert password hash: %v", err)
		}

		out := outcome{
			HashLowerHits: countRows(t, db, `SELECT COUNT(*) FROM users WHERE password_hash = 'abc-hash'`),
			HashExactHits: countRows(t, db, `SELECT COUNT(*) FROM users WHERE password_hash = 'AbC-Hash'`),
		}

		if _, err := db.Exec(`INSERT INTO user_oauth (id, user_id, provider, open_id) VALUES ('00000000-0000-4000-8000-00000000a002', '` + userID + `', 'wechat', 'OpenID-Case')`); err != nil {
			t.Fatalf("insert first oauth identity: %v", err)
		}
		_, err := db.Exec(`INSERT INTO user_oauth (id, user_id, provider, open_id) VALUES ('00000000-0000-4000-8000-00000000a003', '` + userID + `', 'wechat', 'openid-case')`)
		out.OAuthBothInserted = err == nil

		_, roleErr := db.Exec(`INSERT INTO users (id, role) VALUES ('00000000-0000-4000-8000-00000000a004', 'ADMIN')`)
		_, statusErr := db.Exec(`INSERT INTO users (id, status) VALUES ('00000000-0000-4000-8000-00000000a005', 'ACTIVE')`)
		out.RoleUpperRejected = roleErr != nil
		out.StatusUpperRejected = statusErr != nil
		return out
	}

	want := outcome{
		HashLowerHits:       0,
		HashExactHits:       1,
		OAuthBothInserted:   true,
		RoleUpperRejected:   true,
		StatusUpperRejected: true,
	}
	pg := run(t, openPG(t))
	my := run(t, openMySQL(t))

	if pg != want {
		t.Errorf("postgres: outcome = %+v, want %+v", pg, want)
	}
	if my != want {
		t.Errorf("mysql: outcome = %+v, want %+v", my, want)
	}
	if pg != my {
		t.Errorf("engines disagree: postgres=%+v mysql=%+v", pg, my)
	}
}

// TestUserDeleteCascadesAndOrphansAudit：删除用户时，todos / user_oauth
// 必须级联删除，admin_audit_logs 必须保留且 operator_id 置 NULL。
func TestUserDeleteCascadesAndOrphansAudit(t *testing.T) {
	type outcome struct {
		TodoRows          int
		OAuthRows         int
		AuditRows         int
		AuditOperatorNull bool
	}

	run := func(t *testing.T, db *sql.DB) outcome {
		t.Helper()
		resetData(t, db)

		const userID = "00000000-0000-4000-8000-00000000c001"
		for _, q := range []string{
			`INSERT INTO users (id, phone) VALUES ('` + userID + `', '13900000001')`,
			`INSERT INTO todos (id, user_id, title) VALUES ('00000000-0000-4000-8000-00000000c002', '` + userID + `', 'cascade me')`,
			`INSERT INTO user_oauth (id, user_id, provider, open_id) VALUES ('00000000-0000-4000-8000-00000000c003', '` + userID + `', 'wechat', 'openid-cascade')`,
			`INSERT INTO admin_audit_logs (id, operator_id, action) VALUES ('00000000-0000-4000-8000-00000000c004', '` + userID + `', 'role_change')`,
			`DELETE FROM users WHERE id = '` + userID + `'`,
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("exec %q: %v", q, err)
			}
		}

		return outcome{
			TodoRows:          countRows(t, db, `SELECT COUNT(*) FROM todos`),
			OAuthRows:         countRows(t, db, `SELECT COUNT(*) FROM user_oauth`),
			AuditRows:         countRows(t, db, `SELECT COUNT(*) FROM admin_audit_logs`),
			AuditOperatorNull: countRows(t, db, `SELECT COUNT(*) FROM admin_audit_logs WHERE operator_id IS NULL`) == 1,
		}
	}

	want := outcome{TodoRows: 0, OAuthRows: 0, AuditRows: 1, AuditOperatorNull: true}
	pg := run(t, openPG(t))
	my := run(t, openMySQL(t))

	if pg != want {
		t.Errorf("postgres: outcome = %+v, want %+v", pg, want)
	}
	if my != want {
		t.Errorf("mysql: outcome = %+v, want %+v", my, want)
	}
	if pg != my {
		t.Errorf("engines disagree: postgres=%+v mysql=%+v", pg, my)
	}
}

// replayEngine 描述升级回放所需的引擎差异：迁移驱动名、FS 子目录与 DSN 拼装。
type replayEngine struct {
	name     string
	driver   string
	root     string
	adminDSN func() string
	dsnFor   func(t *testing.T, dbName string) string
}

var (
	pgEngine = replayEngine{
		name:     "postgres",
		driver:   "postgres",
		root:     ".",
		adminDSN: func() string { return pgEnv.DSN },
		dsnFor:   pgDSNFor,
	}
	myEngine = replayEngine{
		name:     "mysql",
		driver:   "mysql",
		root:     "mysql",
		adminDSN: func() string { return myEnv.AdminDSN },
		dsnFor:   myDSNFor,
	}
)

func pgDSNFor(t *testing.T, dbName string) string {
	t.Helper()
	u, err := url.Parse(pgEnv.DSN)
	if err != nil {
		t.Fatalf("parse postgres dsn: %v", err)
	}
	u.Path = "/" + dbName
	return u.String()
}

// myDSNFor 基于 root 的 AdminDSN 切换到回放库：test 用户只在初始库上有授权，
// 回放库的迁移与查询必须用 root（PG 侧 test 是超级用户，没有这个问题）。
func myDSNFor(t *testing.T, dbName string) string {
	t.Helper()
	cfg, err := drivermysql.ParseDSN(myEnv.AdminDSN)
	if err != nil {
		t.Fatalf("parse mysql admin dsn: %v", err)
	}
	cfg.DBName = dbName
	return cfg.FormatDSN()
}

// runUpgradeReplay 在 e 指向的引擎里重建空库 dbName，先迁到 oldVersion
// （修复迁移之前的版本），用 seed 写入存量脏数据，再续跑 Up 到 HEAD，
// 最后用 probe 读取行为结果。wantUpErr=true 时要求 Up 必须失败
// （撞号或预检中止场景），probe 在失败后照常读取。
//
// 不用 force 版本号回退：在全量迁移过的库上重放会撞上非幂等 DDL
// （如 PG 000006 的裸 CREATE TABLE）；新库分两段迁移才是真实的老库升级路径。
func runUpgradeReplay[T any](t *testing.T, e replayEngine, dbName string, oldVersion uint, wantUpErr bool, seed func(*sql.DB) error, probe func(*sql.DB) T) T {
	t.Helper()

	admin, err := sql.Open(e.driver, e.adminDSN())
	if err != nil {
		t.Fatalf("%s: open admin connection: %v", e.name, err)
	}
	defer func() { _ = admin.Close() }()

	// 库名是测试内常量；每次重建，避免残留状态让重跑得出不同结论。
	if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + dbName); err != nil {
		t.Fatalf("%s: drop replay database %q: %v", e.name, dbName, err)
	}
	if _, err := admin.Exec(`CREATE DATABASE ` + dbName); err != nil {
		t.Fatalf("%s: create replay database %q: %v", e.name, dbName, err)
	}

	oldDB, err := sql.Open(e.driver, e.dsnFor(t, dbName))
	if err != nil {
		t.Fatalf("%s: open replay connection: %v", e.name, err)
	}
	if err := integration.ApplyMigrationsTo(oldDB, e.driver, migrations.FS, e.root, oldVersion); err != nil {
		t.Fatalf("%s: migrate to old version %d: %v", e.name, oldVersion, err)
	}

	seedDB, err := sql.Open(e.driver, e.dsnFor(t, dbName))
	if err != nil {
		t.Fatalf("%s: open seed connection: %v", e.name, err)
	}
	if err := seed(seedDB); err != nil {
		_ = seedDB.Close()
		t.Fatalf("%s: seed legacy row: %v", e.name, err)
	}
	_ = seedDB.Close()

	headDB, err := sql.Open(e.driver, e.dsnFor(t, dbName))
	if err != nil {
		t.Fatalf("%s: open upgrade connection: %v", e.name, err)
	}
	upErr := integration.ApplyMigrations(headDB, e.driver, migrations.FS, e.root)
	if wantUpErr {
		if upErr == nil {
			t.Fatalf("%s: upgrade to head succeeded, want upgrade abort", e.name)
		}
	} else if upErr != nil {
		t.Fatalf("%s: upgrade to head: %v", e.name, upErr)
	}

	probeDB, err := sql.Open(e.driver, e.dsnFor(t, dbName))
	if err != nil {
		t.Fatalf("%s: open probe connection: %v", e.name, err)
	}
	defer func() { _ = probeDB.Close() }()
	return probe(probeDB)
}

// TestLegacyEmailUpgradeReplay：修复迁移（PG 000005 / MySQL 000003）之前写入
// 的脏邮箱，升级后必须被清洗，且用归一化口径的查询能在两侧同时命中。
// 查询故意写成 `lower(email) = ?` 常量等值：两个引擎都能无条件执行同一语义。
func TestLegacyEmailUpgradeReplay(t *testing.T) {
	const (
		userID     = "00000000-0000-4000-8000-00000000e001"
		dirtyEmail = " Alice@Example.com "
	)

	type outcome struct {
		Stored string
		Hits   int
	}

	seed := func(db *sql.DB) error {
		_, err := db.Exec(`INSERT INTO users (id, email) VALUES ('` + userID + `', '` + dirtyEmail + `')`)
		return err
	}
	probe := func(db *sql.DB) outcome {
		var out outcome
		if err := db.QueryRow(`SELECT email FROM users WHERE id = '` + userID + `'`).Scan(&out.Stored); err != nil {
			t.Fatalf("read stored email: %v", err)
		}
		out.Hits = countRows(t, db, `SELECT COUNT(*) FROM users WHERE lower(email) = 'alice@example.com'`)
		return out
	}

	want := outcome{Stored: "alice@example.com", Hits: 1}
	// 4 = 000005 的前一版；2 = 000003 的前一版。
	pg := runUpgradeReplay(t, pgEngine, "dbparity_email_pg", 4, false, seed, probe)
	my := runUpgradeReplay(t, myEngine, "dbparity_email_my", 2, false, seed, probe)

	if pg != want {
		t.Errorf("postgres: outcome = %+v, want %+v", pg, want)
	}
	if my != want {
		t.Errorf("mysql: outcome = %+v, want %+v", my, want)
	}
	if pg != my {
		t.Errorf("engines disagree: postgres=%+v mysql=%+v", pg, my)
	}
}

// TestLegacyPhoneUpgradeReplay：修复迁移（PG 000007 / MySQL 000002）之前写入
// 的带 +86 前缀和分隔符的手机号，升级后必须清洗成裸 11 位，两侧都能按裸号命中。
func TestLegacyPhoneUpgradeReplay(t *testing.T) {
	const (
		userID     = "00000000-0000-4000-8000-00000000e002"
		dirtyPhone = "+86 138-0013-8000"
	)

	type outcome struct {
		Stored string
		Hits   int
	}

	seed := func(db *sql.DB) error {
		_, err := db.Exec(`INSERT INTO users (id, phone) VALUES ('` + userID + `', '` + dirtyPhone + `')`)
		return err
	}
	probe := func(db *sql.DB) outcome {
		var out outcome
		if err := db.QueryRow(`SELECT phone FROM users WHERE id = '` + userID + `'`).Scan(&out.Stored); err != nil {
			t.Fatalf("read stored phone: %v", err)
		}
		out.Hits = countRows(t, db, `SELECT COUNT(*) FROM users WHERE phone = '13800138000'`)
		return out
	}

	want := outcome{Stored: "13800138000", Hits: 1}
	// 6 = 000007 的前一版；1 = 000002 的前一版。
	pg := runUpgradeReplay(t, pgEngine, "dbparity_phone_pg", 6, false, seed, probe)
	my := runUpgradeReplay(t, myEngine, "dbparity_phone_my", 1, false, seed, probe)

	if pg != want {
		t.Errorf("postgres: outcome = %+v, want %+v", pg, want)
	}
	if my != want {
		t.Errorf("mysql: outcome = %+v, want %+v", my, want)
	}
	if pg != my {
		t.Errorf("engines disagree: postgres=%+v mysql=%+v", pg, my)
	}
}

// TestLegacyPhoneCollisionAbortsUpgrade：两条存量号码清洗后撞到同一标识时，
// 两侧升级都必须中止并把库留在 dirty 状态——静默合并/丢数据比报错更糟。
func TestLegacyPhoneCollisionAbortsUpgrade(t *testing.T) {
	type outcome struct {
		Dirty     bool
		Remaining int // 撞号中止后，两条原始行都应原样保留
	}

	seed := func(db *sql.DB) error {
		if _, err := db.Exec(`INSERT INTO users (id, phone) VALUES ('00000000-0000-4000-8000-00000000d001', '+86 13800138000')`); err != nil {
			return err
		}
		_, err := db.Exec(`INSERT INTO users (id, phone) VALUES ('00000000-0000-4000-8000-00000000d002', '138-0013-8000')`)
		return err
	}
	probe := func(db *sql.DB) outcome {
		return outcome{
			// PG 的 dirty 是 boolean、MySQL 是 tinyint(1)，`WHERE dirty` 两边通用。
			Dirty:     countRows(t, db, `SELECT COUNT(*) FROM schema_migrations WHERE dirty`) == 1,
			Remaining: countRows(t, db, `SELECT COUNT(*) FROM users WHERE phone IN ('+86 13800138000', '138-0013-8000')`),
		}
	}

	want := outcome{Dirty: true, Remaining: 2}
	// 6 = 000007 的前一版；1 = 000002 的前一版。
	pg := runUpgradeReplay(t, pgEngine, "dbparity_collision_pg", 6, true, seed, probe)
	my := runUpgradeReplay(t, myEngine, "dbparity_collision_my", 1, true, seed, probe)

	if pg != want {
		t.Errorf("postgres: outcome = %+v, want %+v", pg, want)
	}
	if my != want {
		t.Errorf("mysql: outcome = %+v, want %+v", my, want)
	}
	if pg != my {
		t.Errorf("engines disagree: postgres=%+v mysql=%+v", pg, my)
	}
}

// TestMySQLIdentityCollationAbortsOnUppercaseEnum：MySQL 000005 的预检必须在
// 发现 'ADMIN'/'ACTIVE' 这类旧 ci CHECK 允许、但 bin 语义不再接受的值时中止，
// 而不是静默把它们转小写（转小写可能把实际未被代码当作 admin 的行变成 admin）。
// 这是 MySQL 独有的迁移（PG 的 CHECK 从一开始就是大小写敏感的）。
func TestMySQLIdentityCollationAbortsOnUppercaseEnum(t *testing.T) {
	type outcome struct {
		Dirty     bool
		Version   int
		Remaining int
	}

	seed := func(db *sql.DB) error {
		_, err := db.Exec(`INSERT INTO users (id, role) VALUES ('00000000-0000-4000-8000-00000000f001', 'ADMIN')`)
		return err
	}
	probe := func(db *sql.DB) outcome {
		var version int
		if err := db.QueryRow(`SELECT version FROM schema_migrations LIMIT 1`).Scan(&version); err != nil {
			t.Fatalf("read schema version: %v", err)
		}
		return outcome{
			Dirty:     countRows(t, db, `SELECT COUNT(*) FROM schema_migrations WHERE dirty`) == 1,
			Version:   version,
			Remaining: countRows(t, db, `SELECT COUNT(*) FROM users WHERE role = 'ADMIN'`),
		}
	}

	want := outcome{Dirty: true, Version: 5, Remaining: 1}
	// 4 = 000004 的版本，即 000005 的前一版。
	got := runUpgradeReplay(t, myEngine, "dbparity_identity_collation_my", 4, true, seed, probe)
	if got != want {
		t.Errorf("mysql: outcome = %+v, want %+v", got, want)
	}
}

// TestMySQLIdentityCollationAbortsOnUppercaseProvider：provider 也会在 000005
// 改成 bin；服务层会把 provider 转小写，但历史/手工写入的 'WeChat' 不能静默
// 保留，否则升级后 OAuth 查询使用的 'wechat' 永远匹配不到这条绑定。
// 预检必须在任何 ALTER 之前中止，并保持原值不变。
func TestMySQLIdentityCollationAbortsOnUppercaseProvider(t *testing.T) {
	type outcome struct {
		Dirty     bool
		Version   int
		Remaining int
	}

	const userID = "00000000-0000-4000-8000-00000000f011"
	seed := func(db *sql.DB) error {
		if _, err := db.Exec(`INSERT INTO users (id) VALUES ('` + userID + `')`); err != nil {
			return err
		}
		_, err := db.Exec(`INSERT INTO user_oauth (id, user_id, provider, open_id)
			VALUES ('00000000-0000-4000-8000-00000000f012', '` + userID + `', 'WeChat', 'provider-legacy')`)
		return err
	}
	probe := func(db *sql.DB) outcome {
		var version int
		if err := db.QueryRow(`SELECT version FROM schema_migrations LIMIT 1`).Scan(&version); err != nil {
			t.Fatalf("read schema version: %v", err)
		}
		return outcome{
			Dirty:     countRows(t, db, `SELECT COUNT(*) FROM schema_migrations WHERE dirty`) == 1,
			Version:   version,
			Remaining: countRows(t, db, `SELECT COUNT(*) FROM user_oauth WHERE provider = 'WeChat'`),
		}
	}

	want := outcome{Dirty: true, Version: 5, Remaining: 1}
	// 4 = 000004 的版本，即 000005 的前一版。
	got := runUpgradeReplay(t, myEngine, "dbparity_identity_provider_my", 4, true, seed, probe)
	if got != want {
		t.Errorf("mysql: outcome = %+v, want %+v", got, want)
	}
}
