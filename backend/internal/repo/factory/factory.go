// Package factory 是仓储层的唯一装配点：按驱动创建连接并选择具体实现。
// 业务装配（app、seed）只依赖 repo.Storage，不直接引用 pg/mysql 子包。
package factory

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"backend/internal/repo"
	"backend/internal/repo/bunstore"
	mysqlrepo "backend/internal/repo/mysql"
	"backend/internal/store"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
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
	Driver           string
	DatabaseURL      string
	MaxConns         int
	MinConns         int
	ConnMaxIdleTime  time.Duration
	ConnMaxLifetime  time.Duration
	StatementTimeout time.Duration // 仅 PostgreSQL 生效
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
		db, err := store.NewMySQL(ctx, opts.DatabaseURL, mysqlOptions(opts), log)
		if err != nil {
			return nil, err
		}
		return &DB{Storage: mysqlrepo.NewStore(db), SQLDB: db}, nil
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

	return &DB{
		Storage: bunstore.New(bun.NewDB(sqlDB, pgdialect.New()), bunstore.Postgres()),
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
		MaxOpenConns:    opts.MaxConns,
		MaxIdleConns:    opts.MinConns,
		ConnMaxIdleTime: opts.ConnMaxIdleTime,
		ConnMaxLifetime: opts.ConnMaxLifetime,
	}
}

// Close 关闭底层连接；两种驱动的 Storage.Close 都会释放各自句柄。
func (d *DB) Close() {
	if d == nil || d.Storage == nil {
		return
	}
	d.Storage.Close()
}
