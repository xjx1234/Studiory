package bunstore

import (
	"context"

	"github.com/uptrace/bun"
)

// Dialect 收敛 bunstore 的方言差异（ADR 0002 决策 2）。
//
// 方法不导出，只有本包能实现；策略由工厂在装配时选择，不做运行时开关。
// 共享 repo 代码只调用策略，不判断引擎。
type Dialect interface {
	// uniqueViolation 判断是否为唯一键冲突（PG 23505 / MySQL 1062）。
	uniqueViolation(err error) bool
	// runTx 以方言的隔离级别与重试策略执行事务。
	runTx(ctx context.Context, db *bun.DB, fn func(context.Context, bun.Tx) error) error
	// updatedAtExpr 返回写 updated_at 的 SQL 表达式（UPDATE 用，INSERT 交给库默认）。
	updatedAtExpr() string
	// likeOp 返回关键字模糊匹配的大小写不敏感算子（ILIKE / LIKE）。
	likeOp() string
	// ciEqCond 返回大小写不敏感等值条件，始终带一个 ? 占位符。
	// column 仅限本包内部固定列名，不得传入外部输入（该值会拼进 SQL）。
	ciEqCond(column string) string
}
