package pg

import (
	"context"
	"errors"

	"backend/internal/repo"
	sqlcgen "backend/internal/repo/sqlc/gen"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type userRepo struct {
	q    *sqlcgen.Queries
	pool *pgxpool.Pool
	tx   pgx.Tx
}

func (r *userRepo) GetByID(ctx context.Context, id uuid.UUID) (*repo.User, error) {
	return r.getByIDOn(ctx, r.q, id)
}

func (r *userRepo) getByIDOn(ctx context.Context, q *sqlcgen.Queries, id uuid.UUID) (*repo.User, error) {
	row, err := q.GetUserByID(ctx, pgtype.UUID{Bytes: to16(id), Valid: true})
	if err != nil {
		return nil, wrapErr(err)
	}
	return userFromRow(row), nil
}

func (r *userRepo) GetByPhone(ctx context.Context, phone string) (*repo.User, error) {
	row, err := r.q.GetUserByPhone(ctx, pgtype.Text{String: phone, Valid: true})
	if err != nil {
		return nil, wrapErr(err)
	}
	return userFromRow(row), nil
}

func (r *userRepo) GetByEmail(ctx context.Context, email string) (*repo.User, error) {
	row, err := r.q.GetUserByEmail(ctx, pgtype.Text{String: email, Valid: true})
	if err != nil {
		return nil, wrapErr(err)
	}
	return userFromRow(row), nil
}

func (r *userRepo) Create(ctx context.Context, in *repo.CreateUserParams) (*repo.User, error) {
	if in == nil {
		return nil, errors.New("create user params is nil")
	}
	params := &sqlcgen.CreateUserParams{
		Phone:        textFromPtr(in.Phone),
		Email:        textFromPtr(in.Email),
		PasswordHash: textFromPtr(in.PasswordHash),
		Nickname:     in.Nickname,
		Avatar:       in.Avatar,
		Role:         in.Role,
	}
	row, err := r.q.CreateUser(ctx, params)
	if err != nil {
		return nil, wrapErr(err)
	}
	return userFromRow(row), nil
}

func (r *userRepo) UpdatePassword(ctx context.Context, id uuid.UUID, passwordHash string) (*repo.User, error) {
	row, err := r.q.UpdateUserPassword(ctx, &sqlcgen.UpdateUserPasswordParams{
		ID:           pgtype.UUID{Bytes: to16(id), Valid: true},
		PasswordHash: pgtype.Text{String: passwordHash, Valid: true},
	})
	if err != nil {
		return nil, wrapErr(err)
	}
	return userFromRow(row), nil
}

func (r *userRepo) UpdatePasswordIfUnchanged(ctx context.Context, id uuid.UUID, expectedHash, newHash string) (bool, error) {
	n, err := r.q.UpdateUserPasswordIfUnchanged(ctx, &sqlcgen.UpdateUserPasswordIfUnchangedParams{
		ID:             pgtype.UUID{Bytes: to16(id), Valid: true},
		PasswordHash:   pgtype.Text{String: newHash, Valid: true},
		PasswordHash_2: pgtype.Text{String: expectedHash, Valid: true},
	})
	if err != nil {
		return false, wrapErr(err)
	}
	return n > 0, nil
}

func (r *userRepo) UpdateProfile(ctx context.Context, id uuid.UUID, nickname, avatar string) (*repo.User, error) {
	row, err := r.q.UpdateUserProfile(ctx, &sqlcgen.UpdateUserProfileParams{
		ID:       pgtype.UUID{Bytes: to16(id), Valid: true},
		Nickname: nickname,
		Avatar:   avatar,
	})
	if err != nil {
		return nil, wrapErr(err)
	}
	return userFromRow(row), nil
}

func (r *userRepo) List(ctx context.Context, params *repo.ListUsersParams) ([]*repo.User, error) {
	if params == nil {
		return nil, errors.New("list users params is nil")
	}
	rows, err := r.q.ListUsers(ctx, &sqlcgen.ListUsersParams{
		Keyword:     params.Keyword,
		Status:      params.Status,
		LimitCount:  params.Limit,
		OffsetCount: params.Offset,
	})
	if err != nil {
		return nil, wrapErr(err)
	}
	users := make([]*repo.User, 0, len(rows))
	for _, row := range rows {
		users = append(users, userFromRow(row))
	}
	return users, nil
}

func (r *userRepo) Count(ctx context.Context, keyword, status string) (int64, error) {
	n, err := r.q.CountUsers(ctx, &sqlcgen.CountUsersParams{
		Keyword: keyword,
		Status:  status,
	})
	if err != nil {
		return 0, wrapErr(err)
	}
	return n, nil
}

func (r *userRepo) UpdateRole(ctx context.Context, id uuid.UUID, role string) (*repo.User, error) {
	var updated *repo.User
	err := r.withAdminTx(ctx, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		active, err := lockActiveAdminIDs(ctx, tx)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id]; isActiveAdmin && role != repo.RoleAdmin && len(active) == 1 {
			return repo.ErrLastAdmin
		}

		row, err := q.UpdateUserRole(ctx, &sqlcgen.UpdateUserRoleParams{
			ID:   pgtype.UUID{Bytes: to16(id), Valid: true},
			Role: role,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				u, getErr := r.getByIDOn(ctx, q, id)
				if getErr != nil {
					return getErr
				}
				updated = u
				return nil
			}
			return wrapErr(err)
		}
		updated = userFromRow(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *userRepo) UpdateStatus(ctx context.Context, id uuid.UUID, status string) (*repo.User, error) {
	var updated *repo.User
	err := r.withAdminTx(ctx, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		active, err := lockActiveAdminIDs(ctx, tx)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id]; isActiveAdmin && status != repo.StatusActive && len(active) == 1 {
			return repo.ErrLastAdmin
		}

		row, err := q.UpdateUserStatus(ctx, &sqlcgen.UpdateUserStatusParams{
			ID:     pgtype.UUID{Bytes: to16(id), Valid: true},
			Status: status,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				u, getErr := r.getByIDOn(ctx, q, id)
				if getErr != nil {
					return getErr
				}
				updated = u
				return nil
			}
			return wrapErr(err)
		}
		updated = userFromRow(row)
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
func (r *userRepo) withAdminTx(ctx context.Context, fn func(pgx.Tx, *sqlcgen.Queries) error) error {
	if r.tx != nil {
		// 已在调用方事务内（例如 WithUserOAuthTx）：复用事务，由调用方提交。
		return fn(r.tx, r.q)
	}

	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := fn(tx, r.q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockActiveAdminIDs 锁定全部 active admin 行并按 id 排序，返回其 id 集合。
// 锁顺序固定，避免两个并发管理操作以相反顺序加锁而互相等待。
func lockActiveAdminIDs(ctx context.Context, tx pgx.Tx) (map[uuid.UUID]struct{}, error) {
	rows, err := tx.Query(ctx,
		`SELECT id FROM users WHERE role = $1 AND status = $2 ORDER BY id FOR UPDATE`,
		repo.RoleAdmin, repo.StatusActive,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	active := make(map[uuid.UUID]struct{})
	for rows.Next() {
		var raw pgtype.UUID
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if raw.Valid {
			active[uuid.UUID(raw.Bytes)] = struct{}{}
		}
	}
	return active, rows.Err()
}

// wrapErr 将底层 PostgreSQL/pgx 错误转换为 repo 层稳定错误。
func wrapErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return repo.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return repo.ErrAlreadyExists
	}
	return err
}

func textFromPtr(p *string) pgtype.Text {
	if p == nil {
		return pgtype.Text{Valid: false}
	}
	return pgtype.Text{String: *p, Valid: true}
}

func to16(id uuid.UUID) [16]byte {
	var b [16]byte
	copy(b[:], id[:])
	return b
}
