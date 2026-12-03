// Package factory 是仓储层的唯一装配点：按驱动创建连接并选择具体实现。
// 业务装配（app、seed）只依赖 repo.Storage，不直接引用 pg/mysql 子包。
package factory

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"backend/internal/repo"
	mysqlrepo "backend/internal/repo/mysql"
	"backend/internal/repo/pg"
	"backend/internal/store"

	"github.com/jackc/pgx/v5/pgxpool"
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

// DB 汇总仓储实现与底层句柄；PG 与 MySQL 只会有一组非 nil。
type DB struct {
	Storage repo.Storage
	PGPool  *pgxpool.Pool
	SQLDB   *sql.DB
}

// Open 按 Driver 创建连接并返回仓储实现。空 Driver 视为 postgres，
// 与配置默认值保持一致；未知驱动直接失败。
func Open(ctx context.Context, opts Options, log *zap.Logger) (*DB, error) {
	switch opts.Driver {
	case "", DriverPostgres:
		pool, err := store.NewPostgres(ctx, opts.DatabaseURL, postgresOptions(opts), log)
		if err != nil {
			return nil, err
		}
		return &DB{Storage: pg.NewStore(pool), PGPool: pool}, nil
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
