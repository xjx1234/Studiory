// Package factory 是仓储层的唯一装配点：按驱动创建连接并选择具体实现。
// 业务装配（app、seed）只依赖 repo.Storage，不直接引用 pg/mysql 子包。
package factory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"backend/internal/repo"
	"backend/internal/repo/bunstore"
	"backend/internal/store"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/mysqldialect"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/extra/bunotel"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

const (
	DriverPostgres = "postgres"
	DriverMySQL    = "mysql"
)

// Options 是驱动无关的连接参数。
// MaxConns/MinConns 在 PG 下是连接池上下限，在 MySQL 下分别对应
// MaxOpenConns/MaxIdleConns（沿用配置层现有口径）。
type Options struct {
	Driver          string
	DatabaseURL     string
	MaxConns        int
	MinConns        int
	ConnMaxIdleTime time.Duration
	ConnMaxLifetime time.Duration
	// StatementTimeout PG：statement_timeout（全部语句）；MySQL：max_execution_time
	// （只读 SELECT，含锁定读锁等待）+ innodb_lock_wait_timeout（DML 锁等待）。
	StatementTimeout time.Duration
	// TracerProvider 是可选的 OTel provider：非 nil 时给 bun 挂查询埋点（traces-only）。
	// bun 引用只允许出现在 repo 层（constraints_test），因此 hook 在这里构造；
	// bunotel 默认只记录占位符 SQL，不记录实参。
	TracerProvider trace.TracerProvider
}

// DB 汇总仓储实现与底层句柄。PG 与 MySQL 都是单池，SQLDB 是唯一句柄。
type DB struct {
	Storage repo.Storage
	SQLDB   *sql.DB
}

// Open 按 Driver 创建连接并返回仓储实现。空 Driver 视为 postgres，
// 与配置默认值保持一致；未知驱动直接失败。
func Open(ctx context.Context, opts Options, log *zap.Logger) (*DB, error) {
	switch opts.Driver {
	case "", DriverPostgres:
		return openPostgres(ctx, opts, log)
	case DriverMySQL:
		return openMySQL(ctx, opts, log)
	default:
		return nil, fmt.Errorf("不支持的数据库驱动 %q（可选：%s、%s）", opts.Driver, DriverPostgres, DriverMySQL)
	}
}

// openPostgres 装配单池 bun Storage：store.NewPostgresSQL → bun.NewDB → bunstore.New，
// 句柄由 bunstore.New 拥有并关闭（ADR 0002 决策 5）。
func openPostgres(ctx context.Context, opts Options, log *zap.Logger) (*DB, error) {
	pgOpts := postgresOptions(opts)
	pgOpts.MinConns = clampMinConns(pgOpts.MinConns, pgOpts.MaxConns)
	sqlDB, err := store.NewPostgresSQL(ctx, opts.DatabaseURL, pgOpts, log)
	if err != nil {
		return nil, err
	}

	bunDB := bun.NewDB(sqlDB, pgdialect.New())
	if opts.TracerProvider != nil {
		bunDB = bunDB.WithQueryHook(bunotel.NewQueryHook(bunotel.WithTracerProvider(opts.TracerProvider)))
	}
	return &DB{
		Storage: bunstore.New(bunDB, bunstore.Postgres()),
		SQLDB:   sqlDB,
	}, nil
}

// openMySQL 装配单池 bun Storage：store.NewMySQL → sql_mode 门禁 → bun.NewDB → bunstore.New，
// 句柄由 bunstore.New 拥有并关闭（ADR 0002 决策 5）。
func openMySQL(ctx context.Context, opts Options, log *zap.Logger) (*DB, error) {
	sqlDB, err := store.NewMySQL(ctx, opts.DatabaseURL, mysqlOptions(opts), log)
	if err != nil {
		return nil, err
	}
	if err := verifyMySQLSessionMode(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}

	bunDB := bun.NewDB(sqlDB, mysqldialect.New())
	if opts.TracerProvider != nil {
		bunDB = bunDB.WithQueryHook(bunotel.NewQueryHook(bunotel.WithTracerProvider(opts.TracerProvider)))
	}
	return &DB{
		Storage: bunstore.New(bunDB, bunstore.MySQL()),
		SQLDB:   sqlDB,
	}, nil
}

// clampMinConns 把 MinConns 钳到 MaxConns 以内（MaxConns <= 0 表示交给驱动默认值，不钳）。
// database/sql 不会拒绝 MaxIdleConns > MaxOpenConns，但实际空闲上限会被静默压低，
// 启动日志口径会与运行期不符。
func clampMinConns(minConns, maxConns int) int {
	if maxConns > 0 && minConns > maxConns {
		return maxConns
	}
	return minConns
}

func postgresOptions(opts Options) store.PostgresOptions {
	return store.PostgresOptions{
		MaxConns:         opts.MaxConns,
		MinConns:         opts.MinConns,
		MaxConnIdle:      opts.ConnMaxIdleTime,
		MaxConnLife:      opts.ConnMaxLifetime,
		StatementTimeout: opts.StatementTimeout,
	}
}

func mysqlOptions(opts Options) store.MySQLOptions {
	return store.MySQLOptions{
		MaxOpenConns:     opts.MaxConns,
		MaxIdleConns:     opts.MinConns,
		ConnMaxIdleTime:  opts.ConnMaxIdleTime,
		ConnMaxLifetime:  opts.ConnMaxLifetime,
		StatementTimeout: opts.StatementTimeout,
	}
}

// verifyMySQLSessionMode 校验会话 sql_mode 不含 NO_BACKSLASH_ESCAPES（T3-1 硬前置）：
// bun 的 mysqldialect 对字符串/JSON 字面量只做 ' 与 \ 双写转义，该 mode 打开时
// 反斜杠不再转义，含反斜杠的入参会被静默写坏。连接由 DSN 参数/全局默认统一建立，
// 抽查一个连接即可 fail-fast，不做运行期降级。只查这一项——ANSI_QUOTES 等
// 不影响 appender 转义口径。
func verifyMySQLSessionMode(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "SELECT @@sql_mode").Scan(&mode); err != nil {
		return fmt.Errorf("读取 MySQL sql_mode 失败: %w", err)
	}
	if strings.Contains(strings.ToUpper(mode), "NO_BACKSLASH_ESCAPES") {
		return fmt.Errorf("MySQL sql_mode 含 NO_BACKSLASH_ESCAPES（当前 %q）：bun 字符串/JSON 转义依赖反斜杠模式，拒绝以该配置启动", mode)
	}
	return nil
}

// Close 关闭底层连接；两种驱动的 Storage.Close 都会释放各自句柄。
func (d *DB) Close() {
	if d == nil || d.Storage == nil {
		return
	}
	d.Storage.Close()
}
