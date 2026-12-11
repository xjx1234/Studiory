package bunstore

import (
	"context"
	"database/sql"
	"errors"
	"time"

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

func (mysqlDialect) likeOp() string { return "LIKE" }

func (mysqlDialect) ciEqCond(column string) string {
	// 列是 ci 排序规则（000005）：裸等值即大小写不敏感，且与存量唯一索引同口径
	// （保留 ci 决策，见台账「排序规则语义差」）；包 lower() 会使唯一索引失效。
	return column + " = ?"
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
