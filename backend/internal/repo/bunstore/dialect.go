package bunstore

import (
	"context"

	"backend/internal/repo"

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
	// 实现可以在内部派生 ctx（重试/超时作用域）；内部 fn 必须使用回调收到的
	// ctx 执行事务内操作，而不是外层 ctx。（WithUserOAuthTx 的回调签名由
	// repo.Storage 决定，不受此约定约束。）
	runTx(ctx context.Context, db *bun.DB, fn func(context.Context, bun.Tx) error) error
	// updatedAtExpr 返回写 updated_at 的 SQL 表达式（UPDATE 用，INSERT 交给库默认）。
	updatedAtExpr() string
	// seekCreatedAtID 为两类引擎生成适合复合索引的严格降序边界。
	seekCreatedAtID(q *bun.SelectQuery, after repo.ListPosition)
	// likeOp 返回关键字模糊匹配的大小写不敏感算子（ILIKE / LIKE）。
	likeOp() string
	// likeEscapeClause 返回 LIKE 的显式转义子句（含前导空格），用于把
	// likePattern 转义后的 \ % _ 解释为字面量。两种方言的反斜杠字面量写法不同：
	// PG（standard_conforming_strings=on）里 '\' 就是一个反斜杠，MySQL 需要 '\\'。
	likeEscapeClause() string
	// ciEqCond 返回大小写不敏感等值条件，始终带一个 ? 占位符。
	// column 仅限本包内部固定列名，不得传入外部输入（该值会拼进 SQL）。
	ciEqCond(column string) string
	// upsertPendingRevocation 以单条语句完成「插入或推进版本」，并返回落库后的版本行。
	// 方言差异：PG 用 ON CONFLICT ... RETURNING，MySQL 用 ON DUPLICATE KEY UPDATE + 回查
	// （MySQL 不支持 RETURNING；不能用「先 UPDATE 再 INSERT」，并发下会撞唯一键）。
	upsertPendingRevocation(ctx context.Context, idb bun.IDB, row *pendingRevocationRow) (*pendingRevocationRow, error)
}
