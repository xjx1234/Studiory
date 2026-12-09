package bunstore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

// Postgres 返回 PostgreSQL 方言策略，由工厂装配时选择。
func Postgres() Dialect { return pgDialect{} }

type pgDialect struct{}

func (pgDialect) uniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (pgDialect) runTx(ctx context.Context, db *bun.DB, fn func(context.Context, bun.Tx) error) error {
	return db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, fn)
}

func (pgDialect) updatedAtExpr() string { return "CURRENT_TIMESTAMP" }

func (pgDialect) likeOp() string { return "ILIKE" }

func (pgDialect) ciEqCond(column string) string {
	// column 仅限本包固定列名；PG 侧用 lower() 对齐 MySQL 的 ci 排序规则语义。
	return "lower(" + column + ") = lower(?)"
}
