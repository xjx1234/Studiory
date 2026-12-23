// Package bunstore 提供基于 bun 的 repo.Storage 实现。
//
// 所有非事务与事务仓储均由 bun 承载，具体仓储集合见 repo.Storage 与各 accessor。
package bunstore

import (
	"context"
	"database/sql"
	"errors"

	"backend/internal/repo"

	"github.com/uptrace/bun"
)

// Store 是 bun 实现的仓储入口。idb 在事务外是 *bun.DB，在事务内是 bun.Tx。
type Store struct {
	db     *bun.DB
	idb    bun.IDB
	tx     bool
	d      Dialect
	ownsDB bool
}

// New 创建拥有 db 的 Store：Close 时关闭 bun 的 database/sql 句柄。
// d 由工厂装配时选择（PG 用 Postgres()）；传 nil 属于装配错误，立即 panic
// 而不是让错误映射在运行期静默降级。
func New(db *bun.DB, d Dialect) *Store {
	requireDialect(d)
	return &Store{db: db, idb: db, d: d, ownsDB: true}
}

// NewBorrowed 创建借用 db 的 Store：句柄由调用方持有并负责关闭，
// 本 Store 的 Close 不关闭任何东西。仅用于测试双跑，不进入生产工厂。
func NewBorrowed(db *bun.DB, d Dialect) *Store {
	requireDialect(d)
	return &Store{db: db, idb: db, d: d}
}

func requireDialect(d Dialect) {
	if d == nil {
		panic("bunstore: Dialect 不能为 nil，须由装配方显式选择方言")
	}
}

func (s *Store) Users() repo.UserRepo {
	return &userRepo{db: s.db, idb: s.idb, tx: s.tx, d: s.d}
}

func (s *Store) OAuth() repo.OAuthRepo {
	return &oauthRepo{idb: s.idb, d: s.d}
}

func (s *Store) Todos() repo.TodoRepo {
	return &todoRepo{idb: s.idb, d: s.d}
}

func (s *Store) Audit() repo.AdminAuditRepo {
	return &auditRepo{idb: s.idb}
}

func (s *Store) PendingRevocations() repo.PendingRevocationRepo {
	return &pendingRevocationRepo{idb: s.idb, d: s.d}
}

func (s *Store) WithUserOAuthTx(ctx context.Context, fn func(repo.UserRepo, repo.OAuthRepo) error) error {
	return s.d.runTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		txStore := &Store{db: s.db, idb: tx, tx: true, d: s.d}
		return fn(txStore.Users(), txStore.OAuth())
	})
}

// WithUserAuditTx 在单事务内执行用户变更、审计写入与吊销补偿登记（ADR 0003 / ADR 0006）。
// 闭包返回错误即整体回滚；MySQL 方言对 1213 会整事务重试，闭包内不得有 DB 外副作用。
func (s *Store) WithUserAuditTx(ctx context.Context, fn func(repo.UserRepo, repo.AdminAuditRepo, repo.PendingRevocationRepo) error) error {
	return s.d.runTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		txStore := &Store{db: s.db, idb: tx, tx: true, d: s.d}
		return fn(txStore.Users(), txStore.Audit(), txStore.PendingRevocations())
	})
}

// WithUserRevocationTx 原子提交密码变更和吊销任务，不要求写管理员审计。
func (s *Store) WithUserRevocationTx(ctx context.Context, fn func(repo.UserRepo, repo.PendingRevocationRepo) error) error {
	return s.d.runTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		txStore := &Store{db: s.db, idb: tx, tx: true, d: s.d}
		return fn(txStore.Users(), txStore.PendingRevocations())
	})
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) Close() {
	if s.ownsDB && s.db != nil {
		_ = s.db.Close()
	}
}

var _ repo.Storage = (*Store)(nil)

func wrapErr(d Dialect, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return repo.ErrNotFound
	}
	if d.uniqueViolation(err) {
		return repo.ErrAlreadyExists
	}
	return err
}

// scaffold:repo-accessors
