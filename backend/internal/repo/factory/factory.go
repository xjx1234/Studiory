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
	"backend/internal/repo/pg"
	"backend/internal/store"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"go.uber.org/zap"
)

const (
	DriverPostgres = "postgres"
	DriverMySQL    = "mysql"

	// pgLegacyShareDivisor / pgLegacyMaxShare：过渡期 legacy pgxpool 只承载
	// Todos/Audit，份额取 DB_MAX_CONNS/4 并封顶 4 个（至少 1），其余给 bun 主池；
	// 总预算不变，避免大配置下 legacy 占用过多连接。
	pgLegacyShareDivisor = 4
	pgLegacyMaxShare     = 4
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

// DB 汇总仓储实现与底层句柄。PG 过渡期 Storage 为 bun + legacy 组合实现，
// 因此 PGPool（legacy 小池）与 SQLDB（bun 主池）同时非 nil；MySQL 只有 SQLDB。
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

// openPostgres 装配过渡期组合 Storage：bun 主池承载 users/OAuth，
// legacy pgxpool 仅承载 Todos/Audit。两个池的 MaxConns 之和等于配置的 DB_MAX_CONNS。
func openPostgres(ctx context.Context, opts Options, log *zap.Logger) (*DB, error) {
	bunMax, legacyMax, err := splitPGPool(opts.MaxConns)
	if err != nil {
		return nil, err
	}

	legacyOpts := postgresOptions(opts)
	legacyOpts.MaxConns = legacyMax
	legacyOpts.MinConns = 0 // legacy 只做过渡承载，不预建空闲连接
	pool, err := store.NewPostgres(ctx, opts.DatabaseURL, legacyOpts, log)
	if err != nil {
		return nil, err
	}

	bunOpts := postgresOptions(opts)
	bunOpts.MaxConns = bunMax
	if bunOpts.MinConns > bunMax {
		bunOpts.MinConns = bunMax
	}
	sqlDB, err := store.NewPostgresSQL(ctx, opts.DatabaseURL, bunOpts, log)
	if err != nil {
		pool.Close()
		return nil, err
	}

	if log != nil {
		log.Info("PostgreSQL 过渡期双池已启用",
			zap.Int("total_max_conns", opts.MaxConns),
			zap.Int("bun_max_conns", bunMax),
			zap.Int("legacy_max_conns", legacyMax),
		)
	}

	return &DB{
		Storage: bunstore.New(bun.NewDB(sqlDB, pgdialect.New()), pg.NewStore(pool), bunstore.Postgres()),
		PGPool:  pool,
		SQLDB:   sqlDB,
	}, nil
}

// splitPGPool 把总连接预算显式切给 bun 主池与 legacy 小池。
// DB_MAX_CONNS < 2 时无法同时满足两个池，直接失败而不是让 pool 默认值隐式放大总量。
func splitPGPool(maxConns int) (bunMax, legacyMax int, err error) {
	if maxConns < 2 {
		return 0, 0, fmt.Errorf("PG 过渡期双池要求 DB_MAX_CONNS >= 2，当前为 %d", maxConns)
	}
	legacyMax = maxConns / pgLegacyShareDivisor
	if legacyMax > pgLegacyMaxShare {
		legacyMax = pgLegacyMaxShare
	}
	if legacyMax < 1 {
		legacyMax = 1
	}
	bunMax = maxConns - legacyMax
	return bunMax, legacyMax, nil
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
