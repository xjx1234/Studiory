// Package bunstore 提供基于 bun 的 repo.Storage 实现。
//
// 过渡期接管 users、OAuth（含事务）与 Audit，todos 仍委托给 legacy
// Storage；Ping/Close 同时覆盖 bun 的 database/sql 句柄与 legacy 句柄。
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
	legacy repo.Storage
	ownsDB bool
}

// New 创建拥有 db 的 Store：Close 时关闭 bun 的 database/sql 句柄。
// d 由工厂装配时选择（PG 用 Postgres()）；传 nil 属于装配错误，立即 panic
// 而不是让错误映射在运行期静默降级。
func New(db *bun.DB, legacy repo.Storage, d Dialect) *Store {
	requireDialect(d)
	return &Store{db: db, idb: db, d: d, legacy: legacy, ownsDB: true}
}

// NewBorrowed 创建借用 db 的 Store：db 由 legacy 持有并负责关闭，
// 本 Store 只关闭 legacy，避免借用方先关掉持有方的连接池。
func NewBorrowed(db *bun.DB, legacy repo.Storage, d Dialect) *Store {
	requireDialect(d)
	return &Store{db: db, idb: db, d: d, legacy: legacy}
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
	return s.legacy.Todos()
}

func (s *Store) Audit() repo.AdminAuditRepo {
	return &auditRepo{idb: s.idb}
}

func (s *Store) WithUserOAuthTx(ctx context.Context, fn func(repo.UserRepo, repo.OAuthRepo) error) error {
	return s.d.runTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		txStore := &Store{db: s.db, idb: tx, tx: true, d: s.d, legacy: s.legacy}
		return fn(txStore.Users(), txStore.OAuth())
	})
}

func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return err
	}
	if s.legacy == nil {
		return nil
	}
	return s.legacy.Ping(ctx)
}

func (s *Store) Close() {
	if s.ownsDB && s.db != nil {
		_ = s.db.Close()
	}
	if s.legacy != nil {
		s.legacy.Close()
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
