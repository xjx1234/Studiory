package store

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"
)

type PostgresOptions struct {
	MaxConns    int
	MinConns    int
	MaxConnIdle time.Duration
	MaxConnLife time.Duration

	// StatementTimeout 通过连接参数 statement_timeout 下发到每个新建连接，
	// 由服务端强制中止超时语句，避免慢查询长期占用连接池（0 = 不设置）。
	StatementTimeout time.Duration
}

// NewPostgresSQL 创建 PostgreSQL 的 database/sql 句柄（pgx stdlib），供 bun 单池使用。
// MaxConns/MinConns 映射为 MaxOpenConns/MaxIdleConns；database/sql 没有“最小连接数”
// 语义，MinConns 在这里只限制空闲连接上限，不会预建连接。
func NewPostgresSQL(ctx context.Context, databaseURL string, opts PostgresOptions, log *zap.Logger) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	applyPostgresStatementTimeout(cfg, opts.StatementTimeout)

	db := stdlib.OpenDB(*cfg)
	if opts.MaxConns > 0 {
		db.SetMaxOpenConns(opts.MaxConns)
	}
	if opts.MinConns > 0 {
		db.SetMaxIdleConns(opts.MinConns)
	}
	if opts.MaxConnIdle > 0 {
		db.SetConnMaxIdleTime(opts.MaxConnIdle)
	}
	if opts.MaxConnLife > 0 {
		db.SetConnMaxLifetime(opts.MaxConnLife)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	if log != nil {
		log.Info("PostgreSQL database/sql 连接成功",
			zap.Int("max_open_conns", opts.MaxConns),
			zap.Int("max_idle_conns", opts.MinConns),
			zap.Duration("statement_timeout", opts.StatementTimeout),
		)
	}

	return db, nil
}

// applyPostgresStatementTimeout 通过连接参数把超时下发到每个新建连接。
// PostgreSQL 的 statement_timeout 单位是毫秒；0 表示不设置。
func applyPostgresStatementTimeout(cfg *pgx.ConnConfig, timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = make(map[string]string, 1)
	}
	cfg.RuntimeParams["statement_timeout"] = strconv.FormatInt(timeout.Milliseconds(), 10)
}
