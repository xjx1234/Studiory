package repo

import "context"

// UserRevocationTxRunner 将密码变更与吊销任务登记放在同一事务中。
// 闭包失败时整体回滚；MySQL 可重试闭包，禁止 Redis 等事务外副作用。
type UserRevocationTxRunner interface {
	WithUserRevocationTx(ctx context.Context, fn func(UserRepo, PendingRevocationRepo) error) error
}

// UserOAuthTxRunner 在单事务内执行用户与 OAuth 绑定相关操作。
type UserOAuthTxRunner interface {
	WithUserOAuthTx(ctx context.Context, fn func(UserRepo, OAuthRepo) error) error
}

// UserAuditTxRunner 在单事务内执行用户变更、审计写入与吊销补偿登记（ADR 0003 / ADR 0006）。
// 三者同生共死：闭包返回错误即整体回滚（fail-closed）。
// MySQL 方言对 1213 死锁会整事务重试，闭包内不得有 DB 外副作用。
type UserAuditTxRunner interface {
	WithUserAuditTx(ctx context.Context, fn func(UserRepo, AdminAuditRepo, PendingRevocationRepo) error) error
}
