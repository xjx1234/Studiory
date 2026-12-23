package bunstore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"backend/internal/repo"

	"github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun"
)

// 与 legacy mysql.withAdminTx 的重试口径一致（T3-7 删除 legacy 实现后以此为唯一口径）：
// 最多 3 次，第 n 次失败后等待 n×10ms 再试。
const (
	mysqlTxMaxAttempts = 3
	mysqlTxRetryDelay  = 10 * time.Millisecond
)

// MySQL 返回 MySQL 方言策略，由工厂装配时选择。
func MySQL() Dialect { return mysqlDialect{} }

type mysqlDialect struct{}

func (mysqlDialect) uniqueViolation(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// runTx 以 READ COMMITTED 执行事务，并只对 InnoDB 死锁（1213）整体重试：
// 死锁时 InnoDB 已回滚整个事务，重跑闭包安全（回调必须无 DB 外副作用）。
// 锁等待超时（1205）不重试——它默认等满 innodb_lock_wait_timeout（默认 50s）
// 才返回，重试只会放大尾延迟。
//
// 重试经本方法同时覆盖 WithUserOAuthTx、WithUserAuditTx 与后台守卫事务；
// 回调只能做 DB 操作（ADR 0003：审计闭包内的指标/吊销在事务外执行）；
// legacy MySQL 的 WithUserOAuthTx 不重试，此处属于接受的行为升级
// （唯一生产调用方 login.go 的回调为纯 DB 操作，T2-0 已核实）。
func (mysqlDialect) runTx(ctx context.Context, db *bun.DB, fn func(context.Context, bun.Tx) error) error {
	return retryDeadlock(ctx, func() error {
		return db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, fn)
	})
}

func (mysqlDialect) updatedAtExpr() string { return "CURRENT_TIMESTAMP(6)" }

func (mysqlDialect) seekCreatedAtID(q *bun.SelectQuery, after repo.ListPosition) {
	// 展开行比较，便于 MySQL 对联合索引的两列执行范围扫描。
	at := after.CreatedAt.UTC()
	q.Where("(created_at < ? OR (created_at = ? AND id < ?))", at, at, after.ID)
}

func (mysqlDialect) likeOp() string { return "LIKE" }

// likeEscapeClause：MySQL 会解释字符串字面量里的反斜杠，'\\' 才是一个反斜杠
// （ESCAPE 要求恰好一个字符，写 '\' 会被解析成未闭合的转义序列）。
func (mysqlDialect) likeEscapeClause() string { return ` ESCAPE '\\'` }

func (mysqlDialect) ciEqCond(column string) string {
	// 列是 ci 排序规则（000005）：裸等值即大小写不敏感，且与存量唯一索引同口径
	// （保留 ci 决策，见台账「排序规则语义差」）；包 lower() 会使唯一索引失效。
	return column + " = ?"
}

// upsertPendingRevocation：MySQL 没有 RETURNING，写入后在同一事务内回查。
// 回查是安全的：本事务已对 user_id 持有互斥的行（插入或更新都会加锁）。
//
// VALUES(col) 在 8.0.20+ 被标记为 deprecated 但仍受支持（CI 钉 8.4）；
// 换成 `AS new` 别名语法需要改 bun 生成的 INSERT 前缀，代价大于收益。
func (mysqlDialect) upsertPendingRevocation(ctx context.Context, idb bun.IDB, row *pendingRevocationRow) (*pendingRevocationRow, error) {
	_, err := idb.NewInsert().
		Model(row).
		On("DUPLICATE KEY UPDATE" +
			" request_id = VALUES(request_id)," +
			" version = version + 1," +
			" boundary_at = VALUES(boundary_at)," +
			" requested_at = VALUES(requested_at)," +
			" attempts = 0," +
			" last_attempt_at = NULL," +
			" next_attempt_at = VALUES(next_attempt_at)," +
			" last_error = NULL").
		Exec(ctx)
	if err != nil {
		return nil, err
	}

	out := new(pendingRevocationRow)
	if err := idb.NewSelect().Model(out).Where("user_id = ?", row.UserID).Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// retryDeadlock 只重试 *mysql.MySQLError 1213；每次尝试自行开启新事务。
func retryDeadlock(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 1; attempt <= mysqlTxMaxAttempts; attempt++ {
		err = fn()
		if !isMySQLDeadlock(err) {
			return err
		}
		if attempt == mysqlTxMaxAttempts {
			break
		}

		timer := time.NewTimer(time.Duration(attempt) * mysqlTxRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

func isMySQLDeadlock(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1213
}
