package bunstore

import (
	"context"
	"database/sql"
	"errors"

	"backend/internal/repo"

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

func (pgDialect) seekCreatedAtID(q *bun.SelectQuery, after repo.ListPosition) {
	q.Where("(created_at, id) < (?, ?)", after.CreatedAt.UTC(), after.ID)
}

func (pgDialect) likeOp() string { return "ILIKE" }

// likeEscapeClause：PG 的字符串字面量不转义反斜杠，'\' 即单个反斜杠。
func (pgDialect) likeEscapeClause() string { return ` ESCAPE '\'` }

func (pgDialect) ciEqCond(column string) string {
	// column 仅限本包固定列名；PG 侧用 lower() 对齐 MySQL 的 ci 排序规则语义。
	return "lower(" + column + ") = lower(?)"
}

// upsertPendingRevocation：已有行则换发 request_id、version+1 并重置重试状态，
// RETURNING 直接拿回落库值。
//
// version 的右值必须用目标表别名 pr 限定（由 pendingRevocationRow 声明）：
// bun 生成 INSERT ... AS pr 后，原表名不可见（42P01）；不限定又会与
// EXCLUDED.version 歧义（42702）。左值保持列名，右值从现有行递增。
func (pgDialect) upsertPendingRevocation(ctx context.Context, idb bun.IDB, row *pendingRevocationRow) (*pendingRevocationRow, error) {
	out := new(pendingRevocationRow)
	err := idb.NewInsert().
		Model(row).
		On("CONFLICT (user_id) DO UPDATE SET"+
			" request_id = EXCLUDED.request_id,"+
			" version = pr.version + 1,"+
			" boundary_at = EXCLUDED.boundary_at,"+
			" requested_at = EXCLUDED.requested_at,"+
			" attempts = 0,"+
			" last_attempt_at = NULL,"+
			" next_attempt_at = EXCLUDED.next_attempt_at,"+
			" last_error = NULL").
		Returning("*").
		Scan(ctx, out)
	if err != nil {
		return nil, err
	}
	return out, nil
}
