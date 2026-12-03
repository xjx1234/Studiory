package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"backend/internal/repo"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
)

const (
	adminTxMaxAttempts = 3
	adminTxRetryDelay  = 10 * time.Millisecond
)

type Store struct {
	db *sql.DB
	q  executor
	tx *sql.Tx
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func NewStore(db *sql.DB) *Store { return &Store{db: db, q: db} }

func (s *Store) Users() repo.UserRepo {
	return &userRepo{db: s.db, q: s.q, tx: s.tx}
}
func (s *Store) OAuth() repo.OAuthRepo          { return &oauthRepo{q: s.q} }
func (s *Store) Todos() repo.TodoRepo           { return &todoRepo{q: s.q} }
func (s *Store) Audit() repo.AdminAuditRepo     { return &auditRepo{q: s.q} }
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
func (s *Store) Close()                         { _ = s.db.Close() }

func (s *Store) WithUserOAuthTx(ctx context.Context, fn func(repo.UserRepo, repo.OAuthRepo) error) error {
	// 与 withAdminTx 同用 READ COMMITTED：调用方可能在同一事务内执行后台守卫，
	// 而 OAuth 建号流程不依赖 REPEATABLE READ 的快照语义。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	txStore := &Store{db: s.db, q: tx, tx: tx}
	if err := fn(txStore.Users(), txStore.OAuth()); err != nil {
		return err
	}
	return tx.Commit()
}

func wrapErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return repo.ErrNotFound
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
		return repo.ErrAlreadyExists
	}
	return err
}

// userColumns 返回带表前缀的 users 查询列表。单表查询传空串；
// 与 user_oauth JOIN 时必须传 "u."——两表同有 id/created_at，
// 裸列名会报 Error 1052 (ambiguous)，与 PG 侧 SELECT u.* 行为对齐。
func userColumns(prefix string) string {
	return prefix + strings.Join([]string{
		"id", "phone", "email", "password_hash", "nickname", "avatar",
		"role", "status", "created_at", "updated_at",
	}, ","+prefix)
}

type userRepo struct {
	db *sql.DB
	q  executor
	tx *sql.Tx
}

func (r *userRepo) GetByID(ctx context.Context, id uuid.UUID) (*repo.User, error) {
	return r.getByIDOn(ctx, r.q, id)
}

func (r *userRepo) getByIDOn(ctx context.Context, q executor, id uuid.UUID) (*repo.User, error) {
	return scanUser(q.QueryRowContext(ctx, `SELECT `+userColumns("")+` FROM users WHERE id=? LIMIT 1`, id.String()))
}

func (r *userRepo) GetByPhone(ctx context.Context, phone string) (*repo.User, error) {
	return scanUser(r.q.QueryRowContext(ctx, `SELECT `+userColumns("")+` FROM users WHERE phone=? LIMIT 1`, phone))
}
func (r *userRepo) GetByEmail(ctx context.Context, email string) (*repo.User, error) {
	return scanUser(r.q.QueryRowContext(ctx, `SELECT `+userColumns("")+` FROM users WHERE email=? LIMIT 1`, email))
}
func (r *userRepo) Create(ctx context.Context, in *repo.CreateUserParams) (*repo.User, error) {
	if in == nil {
		return nil, errors.New("create user params is nil")
	}
	id := uuid.New()
	_, err := r.q.ExecContext(ctx, `INSERT INTO users (id, phone, email, password_hash, nickname, avatar, role) VALUES (?, ?, ?, ?, ?, ?, ?)`, id.String(), in.Phone, in.Email, in.PasswordHash, in.Nickname, in.Avatar, in.Role)
	if err != nil {
		return nil, wrapErr(err)
	}
	return r.GetByID(ctx, id)
}
func (r *userRepo) UpdatePassword(ctx context.Context, id uuid.UUID, passwordHash string) (*repo.User, error) {
	return r.update(ctx, id, `UPDATE users SET password_hash=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=?`, passwordHash, id.String())
}
func (r *userRepo) UpdatePasswordIfUnchanged(ctx context.Context, id uuid.UUID, expectedHash, newHash string) (bool, error) {
	res, err := r.q.ExecContext(ctx,
		`UPDATE users SET password_hash=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=? AND password_hash=?`,
		newHash, id.String(), expectedHash)
	if err != nil {
		return false, wrapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
func (r *userRepo) UpdateProfile(ctx context.Context, id uuid.UUID, nickname, avatar string) (*repo.User, error) {
	return r.update(ctx, id, `UPDATE users SET nickname=?, avatar=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=?`, nickname, avatar, id.String())
}
func (r *userRepo) UpdateRole(ctx context.Context, id uuid.UUID, role string) (*repo.User, error) {
	var updated *repo.User
	err := r.withAdminTx(ctx, func(q executor) error {
		active, err := lockActiveAdminIDs(ctx, q)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id.String()]; isActiveAdmin && role != repo.RoleAdmin && len(active) == 1 {
			return repo.ErrLastAdmin
		}

		if _, err := q.ExecContext(ctx,
			`UPDATE users SET role=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=?`,
			role, id.String()); err != nil {
			return wrapErr(err)
		}
		u, err := r.getByIDOn(ctx, q, id)
		if err != nil {
			return err
		}
		updated = u
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *userRepo) UpdateStatus(ctx context.Context, id uuid.UUID, status string) (*repo.User, error) {
	var updated *repo.User
	err := r.withAdminTx(ctx, func(q executor) error {
		active, err := lockActiveAdminIDs(ctx, q)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id.String()]; isActiveAdmin && status != repo.StatusActive && len(active) == 1 {
			return repo.ErrLastAdmin
		}

		if _, err := q.ExecContext(ctx,
			`UPDATE users SET status=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=?`,
			status, id.String()); err != nil {
			return wrapErr(err)
		}
		u, err := r.getByIDOn(ctx, q, id)
		if err != nil {
			return err
		}
		updated = u
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// withAdminTx 在事务内串行化后台角色/状态变更。
// 所有 active admin 行按 id 顺序加行锁：并发降权/禁用不同管理员时，后一个事务
// 必须等前一个提交后重新读取「还有多少 active admin」，避免两个事务各自基于
// 旧快照同时放行，最终把系统里的管理员清零。
//
// 本地事务使用 READ COMMITTED：REPEATABLE READ 下「没有任何 active admin」的
// SELECT ... FOR UPDATE 会留下 gap lock，两个并发晋升普通用户的事务随后各自
// 插入 active admin 索引项时可能互相死锁（1213）。RC 不取 gap lock，已存在
// active admin 时的行锁串行化保持不变；剩余死锁由 retryOnDeadlock 重试，
// 此时整个事务已被 InnoDB 回滚，重跑闭包是安全的。
func (r *userRepo) withAdminTx(ctx context.Context, fn func(executor) error) error {
	if r.tx != nil {
		// 调用方持有事务边界与隔离级别，无法在这里安全地重试整个事务；
		// 当前 WithUserOAuthTx 也使用 READ COMMITTED，不会走 RR 的 gap-lock 路径。
		return fn(r.tx)
	}
	return retryOnDeadlock(ctx, func() error {
		return r.runAdminTx(ctx, fn)
	})
}

func (r *userRepo) runAdminTx(ctx context.Context, fn func(executor) error) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// retryOnDeadlock 只重试 InnoDB 死锁（1213）：死锁时整个事务已被回滚，重跑闭包安全。
// 锁等待超时（1205）不在此列——它默认要等 innodb_lock_wait_timeout（默认 50s）才返回，
// 重试只会放大尾延迟；若目标环境调短了超时、需要吸收瞬时锁等待，应单独评估重试上限。
func retryOnDeadlock(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 1; attempt <= adminTxMaxAttempts; attempt++ {
		err = fn()
		if !isMySQLDeadlock(err) {
			return err
		}
		if attempt == adminTxMaxAttempts {
			break
		}

		timer := time.NewTimer(time.Duration(attempt) * adminTxRetryDelay)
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

// lockActiveAdminIDs 锁定全部 active admin 行并按 id 排序，返回其 id 集合。
// 锁顺序固定，避免两个并发管理操作以相反顺序加锁而互相等待。
func lockActiveAdminIDs(ctx context.Context, q executor) (map[string]struct{}, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id FROM users WHERE role=? AND status=? ORDER BY id FOR UPDATE`,
		repo.RoleAdmin, repo.StatusActive)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	active := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = struct{}{}
	}
	return active, rows.Err()
}
func (r *userRepo) update(ctx context.Context, id uuid.UUID, query string, args ...any) (*repo.User, error) {
	if _, err := r.q.ExecContext(ctx, query, args...); err != nil {
		return nil, wrapErr(err)
	}
	return r.GetByID(ctx, id)
}
func (r *userRepo) List(ctx context.Context, p *repo.ListUsersParams) ([]*repo.User, error) {
	if p == nil {
		return nil, errors.New("list users params is nil")
	}
	pattern := "%" + p.Keyword + "%"
	rows, err := r.q.QueryContext(ctx, `SELECT `+userColumns("")+` FROM users WHERE (?='' OR phone LIKE ? OR email LIKE ? OR nickname LIKE ?) AND (?='' OR status=?) ORDER BY created_at DESC LIMIT ? OFFSET ?`, p.Keyword, pattern, pattern, pattern, p.Status, p.Status, p.Limit, p.Offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	users := make([]*repo.User, 0)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}
func (r *userRepo) Count(ctx context.Context, keyword, status string) (int64, error) {
	var n int64
	err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE (?='' OR phone LIKE ? OR email LIKE ? OR nickname LIKE ?) AND (?='' OR status=?)`, keyword, "%"+keyword+"%", "%"+keyword+"%", "%"+keyword+"%", status, status).Scan(&n)
	return n, err
}

type scanner interface{ Scan(...any) error }

func scanUser(row scanner) (*repo.User, error) {
	u := new(repo.User)
	var id string
	err := row.Scan(&id, &u.Phone, &u.Email, &u.PasswordHash, &u.Nickname, &u.Avatar, &u.Role, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return nil, wrapErr(err)
	}
	u.ID, err = uuid.Parse(id)
	if err != nil {
		return nil, fmt.Errorf("parse user id: %w", err)
	}
	return u, nil
}

type oauthRepo struct{ q executor }

func (r *oauthRepo) GetOAuth(ctx context.Context, provider, openID string) (*repo.UserOAuth, error) {
	o := new(repo.UserOAuth)
	var id, userID string
	err := r.q.QueryRowContext(ctx, `SELECT id, user_id, provider, open_id, created_at FROM user_oauth WHERE provider=? AND open_id=? LIMIT 1`, provider, openID).Scan(&id, &userID, &o.Provider, &o.OpenID, &o.CreatedAt)
	if err != nil {
		return nil, wrapErr(err)
	}
	o.ID, err = uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	o.UserID, err = uuid.Parse(userID)
	if err != nil {
		return nil, err
	}
	return o, nil
}
func (r *oauthRepo) CreateOAuth(ctx context.Context, userID uuid.UUID, provider, openID string) (*repo.UserOAuth, error) {
	id := uuid.New()
	_, err := r.q.ExecContext(ctx, `INSERT INTO user_oauth (id, user_id, provider, open_id) VALUES (?, ?, ?, ?)`, id.String(), userID.String(), provider, openID)
	if err != nil {
		return nil, wrapErr(err)
	}
	return r.GetOAuth(ctx, provider, openID)
}
func (r *oauthRepo) GetUserByOAuth(ctx context.Context, provider, openID string) (*repo.User, error) {
	return scanUser(r.q.QueryRowContext(ctx, `SELECT `+userColumns("u.")+` FROM users u JOIN user_oauth o ON o.user_id=u.id WHERE o.provider=? AND o.open_id=? LIMIT 1`, provider, openID))
}

type todoRepo struct{ q executor }

func scanTodo(row scanner) (*repo.Todo, error) {
	t := new(repo.Todo)
	var id, userID string
	err := row.Scan(&id, &userID, &t.Title, &t.Done, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, wrapErr(err)
	}
	t.ID, err = uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	t.UserID, err = uuid.Parse(userID)
	return t, err
}
func (r *todoRepo) CountByUserID(ctx context.Context, id uuid.UUID) (int64, error) {
	var n int64
	err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM todos WHERE user_id=?`, id.String()).Scan(&n)
	return n, err
}
func (r *todoRepo) ListByUserIDPaginated(ctx context.Context, id uuid.UUID, limit, offset int32) ([]repo.Todo, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT id, user_id, title, done, created_at, updated_at FROM todos WHERE user_id=? ORDER BY created_at DESC LIMIT ? OFFSET ?`, id.String(), limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]repo.Todo, 0)
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}
func (r *todoRepo) GetByIDAndUserID(ctx context.Context, id, userID uuid.UUID) (*repo.Todo, error) {
	return scanTodo(r.q.QueryRowContext(ctx, `SELECT id, user_id, title, done, created_at, updated_at FROM todos WHERE id=? AND user_id=? LIMIT 1`, id.String(), userID.String()))
}
func (r *todoRepo) Create(ctx context.Context, userID uuid.UUID, title string) (*repo.Todo, error) {
	id := uuid.New()
	_, err := r.q.ExecContext(ctx, `INSERT INTO todos (id, user_id, title) VALUES (?, ?, ?)`, id.String(), userID.String(), title)
	if err != nil {
		return nil, err
	}
	return r.GetByIDAndUserID(ctx, id, userID)
}
func (r *todoRepo) Update(ctx context.Context, id, userID uuid.UUID, title string, done bool) (*repo.Todo, error) {
	_, err := r.q.ExecContext(ctx, `UPDATE todos SET title=?, done=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=? AND user_id=?`, title, done, id.String(), userID.String())
	if err != nil {
		return nil, err
	}
	return r.GetByIDAndUserID(ctx, id, userID)
}
func (r *todoRepo) Delete(ctx context.Context, id, userID uuid.UUID) error {
	res, err := r.q.ExecContext(ctx, `DELETE FROM todos WHERE id=? AND user_id=?`, id.String(), userID.String())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return repo.ErrNotFound
	}
	return nil
}

var _ repo.Storage = (*Store)(nil)
