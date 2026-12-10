//go:build integration

package factory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/repo/bunstore"
	"backend/internal/testutil/integration"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
)

// 两个用例分开命名，CI 分别用 -run 过滤到各自的 PG/MySQL 步骤，便于失败定位；
// 两个步骤是独立的 go test 进程，仍会各自启动一次容器，若后续在意启动开销可再合并。

func TestFactoryPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	env, err := integration.StartPostgres(ctx)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		env.Close(cleanupCtx)
	})

	opts := Options{
		Driver:           DriverPostgres,
		DatabaseURL:      env.DSN,
		MaxConns:         3,
		MinConns:         1,
		ConnMaxIdleTime:  2 * time.Minute,
		ConnMaxLifetime:  10 * time.Minute,
		StatementTimeout: 250 * time.Millisecond,
	}
	opened, err := Open(ctx, opts, zap.NewNop())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}

	if opened.Storage == nil || opened.SQLDB == nil {
		t.Fatalf("postgres handles = storage:%v sqldb:%v",
			opened.Storage != nil, opened.SQLDB != nil)
	}
	if got := opened.SQLDB.Stats().MaxOpenConnections; got != opts.MaxConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, opts.MaxConns)
	}

	// statement_timeout 在单池 database/sql 句柄上必须生效。
	assertStatementTimeout(t, func() error {
		_, err := opened.SQLDB.ExecContext(ctx, "SELECT pg_sleep(1)")
		return err
	})

	if err := opened.Storage.Ping(ctx); err != nil {
		t.Fatalf("storage ping: %v", err)
	}

	opened.Close()
	if err := opened.SQLDB.PingContext(ctx); err == nil {
		t.Fatal("postgres pool ping after Close: expected error")
	}

	// T2-4 验收：DB_MAX_CONNS=1 可启动（单池不再有双池下限约束）。
	single, err := Open(ctx, Options{Driver: DriverPostgres, DatabaseURL: env.DSN, MaxConns: 1}, zap.NewNop())
	if err != nil {
		t.Fatalf("open postgres with MaxConns=1: %v", err)
	}
	t.Cleanup(single.Close)
	if got := single.SQLDB.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxConns=1 MaxOpenConnections = %d, want 1", got)
	}
	if err := single.Storage.Ping(ctx); err != nil {
		t.Fatalf("MaxConns=1 storage ping: %v", err)
	}

	defaulted, err := Open(ctx, Options{DatabaseURL: env.DSN, MaxConns: 2}, zap.NewNop())
	if err != nil {
		t.Fatalf("open with empty driver: %v", err)
	}
	t.Cleanup(defaulted.Close)
	if defaulted.SQLDB == nil {
		t.Fatal("empty driver should default to postgres")
	}
}

func assertStatementTimeout(t *testing.T, exec func() error) {
	t.Helper()
	err := exec()
	if err == nil {
		t.Fatal("expected statement timeout, got nil")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("expected PostgreSQL 57014 query_canceled, got %v", err)
	}
}

func TestFactoryMySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	env, err := integration.StartMySQL(ctx)
	if err != nil {
		t.Fatalf("start mysql: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		env.Close(cleanupCtx)
	})

	opened, err := Open(ctx, Options{
		Driver:           DriverMySQL,
		DatabaseURL:      env.DSN,
		MaxConns:         3,
		MinConns:         1,
		ConnMaxIdleTime:  2 * time.Minute,
		ConnMaxLifetime:  10 * time.Minute,
		StatementTimeout: 250 * time.Millisecond,
	}, zap.NewNop())
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}

	if opened.Storage == nil || opened.SQLDB == nil {
		t.Fatalf("mysql handles = storage:%v sqldb:%v", opened.Storage != nil, opened.SQLDB != nil)
	}
	// T3-4 验收：MySQL 生产装配与 PG 同为 bunstore 单池。
	if _, ok := opened.Storage.(*bunstore.Store); !ok {
		t.Fatalf("mysql storage = %T, want *bunstore.Store", opened.Storage)
	}
	if got := opened.SQLDB.Stats().MaxOpenConnections; got != 3 {
		t.Fatalf("MaxOpenConnections = %d, want 3", got)
	}
	if err := opened.Storage.Ping(ctx); err != nil {
		t.Fatalf("storage ping: %v", err)
	}

	// T3-6 验收：statement 预算经 DSN 参数下发（max_execution_time /
	// innodb_lock_wait_timeout），三条边界见 assertStatementBudgetMySQL。
	assertStatementBudgetMySQL(t, ctx, opened.SQLDB)

	opened.Close()
	if err := opened.SQLDB.PingContext(ctx); err == nil {
		t.Fatal("db ping after Close: expected error")
	}

	// T3-2 sql_mode 守卫：默认 mode 的放行已由上方的成功 Open 覆盖；
	// 这里通过 DSN 把会话 sql_mode 注入 NO_BACKSLASH_ESCAPES，启动必须失败。
	brokenDSN, err := dsnWithSQLMode(env.DSN, "NO_BACKSLASH_ESCAPES")
	if err != nil {
		t.Fatalf("build sql_mode dsn: %v", err)
	}
	if _, err := Open(ctx, Options{Driver: DriverMySQL, DatabaseURL: brokenDSN}, zap.NewNop()); err == nil {
		t.Fatal("open with NO_BACKSLASH_ESCAPES: expected start-up failure")
	} else if !strings.Contains(err.Error(), "NO_BACKSLASH_ESCAPES") {
		t.Fatalf("unexpected error for broken sql_mode: %v", err)
	}
}

// assertStatementBudgetMySQL 验证 T3-6 的三条语句预算边界（机制见
// store.applyMySQLStatementTimeout）：
//  1. 扫描型只读 SELECT 超预算报 3024；
//  2. 锁定读（FOR UPDATE）的锁等待同样受 max_execution_time 约束（3024）；
//  3. 被锁 DML 不受 max_execution_time 约束，由同预算的 innodb_lock_wait_timeout
//     兜底（1205）。
//
// SLEEP()/BENCHMARK() 会吸收中断（返回 1/0 而非报错），不能作为断言探针；
// 这里用 8000×8000 的 cross join 制造真实的扫描耗时。
func assertStatementBudgetMySQL(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()

	seedCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var insert strings.Builder
	insert.WriteString("INSERT IGNORE INTO probe_stmt (id) VALUES ")
	for i := 1; i <= 8000; i++ {
		if i > 1 {
			insert.WriteByte(',')
		}
		fmt.Fprintf(&insert, "(%d)", i)
	}
	for _, stmt := range []string{
		"CREATE TABLE IF NOT EXISTS probe_stmt (id INT PRIMARY KEY)",
		"CREATE TABLE IF NOT EXISTS probe_stmt_lock (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)",
		insert.String(),
		"REPLACE INTO probe_stmt_lock (id, v) VALUES (1, 0)",
	} {
		if _, err := db.ExecContext(seedCtx, stmt); err != nil {
			t.Fatalf("seed probe tables: %v", err)
		}
	}

	// holdRowLock 占用一个连接并持有 probe_stmt_lock id=1 的行锁；
	// subtest 结束时关闭连接，未提交事务随之回滚、行锁释放。
	holdRowLock := func(t *testing.T) {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("guard conn: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := conn.ExecContext(ctx, "START TRANSACTION"); err != nil {
			t.Fatalf("guard begin: %v", err)
		}
		if _, err := conn.ExecContext(ctx, "SELECT v FROM probe_stmt_lock WHERE id = 1 FOR UPDATE"); err != nil {
			t.Fatalf("guard lock: %v", err)
		}
	}

	t.Run("scan select times out", func(t *testing.T) {
		start := time.Now()
		var n int64
		err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM probe_stmt a JOIN probe_stmt b ON a.id <> b.id").Scan(&n)
		elapsed := time.Since(start)
		requireMySQLError(t, err, 3024)
		if elapsed > 5*time.Second {
			t.Fatalf("3024 after %v, want bounded by statement timeout", elapsed)
		}
		if err := db.PingContext(ctx); err != nil {
			t.Fatalf("connection unusable after 3024: %v", err)
		}
	})

	t.Run("locked select times out", func(t *testing.T) {
		holdRowLock(t)
		start := time.Now()
		_, err := db.ExecContext(ctx, "SELECT v FROM probe_stmt_lock WHERE id = 1 FOR UPDATE")
		elapsed := time.Since(start)
		requireMySQLError(t, err, 3024)
		if elapsed > 5*time.Second {
			t.Fatalf("3024 after %v, want bounded by statement timeout", elapsed)
		}
	})

	t.Run("locked dml falls back to lock wait timeout", func(t *testing.T) {
		holdRowLock(t)
		start := time.Now()
		_, err := db.ExecContext(ctx, "UPDATE probe_stmt_lock SET v = v + 1 WHERE id = 1")
		elapsed := time.Since(start)
		requireMySQLError(t, err, 1205)
		// 锁等待预算 = ceil(250ms) = 1s；若被 max_execution_time 抢先会是 3024@250ms。
		if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
			t.Fatalf("1205 after %v, want ~innodb_lock_wait_timeout (1s)", elapsed)
		}
	})
}

func requireMySQLError(t *testing.T, err error, number uint16) {
	t.Helper()
	var me *drivermysql.MySQLError
	if !errors.As(err, &me) || me.Number != number {
		t.Fatalf("want MySQL error %d, got %v", number, err)
	}
}

// dsnWithSQLMode 在 DSN 参数里注入会话 sql_mode（go-sql-driver 对未知参数
// 逐连接执行 SET <param> = <value>，值是字面量、需自带引号）。
// 注意：整体覆盖 sql_mode 而非追加。当前仅用于构造「坏 mode」断言；
// 若将来要拼「默认 mode + 额外 flag」的组合，须先查询当前值再拼接，
// 不能直接复用本函数。
func dsnWithSQLMode(dsn, mode string) (string, error) {
	cfg, err := drivermysql.ParseDSN(dsn)
	if err != nil {
		return "", err
	}
	cfg.Params["sql_mode"] = "'" + mode + "'"
	return cfg.FormatDSN(), nil
}
