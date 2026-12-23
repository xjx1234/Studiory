package repo

import "context"

// Storage groups database-specific repositories behind the same application contract.
type Storage interface {
	UserOAuthTxRunner
	UserAuditTxRunner
	UserRevocationTxRunner
	Users() UserRepo
	OAuth() OAuthRepo
	Todos() TodoRepo
	Audit() AdminAuditRepo
	PendingRevocations() PendingRevocationRepo
	// scaffold:repositories
	Ping(context.Context) error
	Close()
}
