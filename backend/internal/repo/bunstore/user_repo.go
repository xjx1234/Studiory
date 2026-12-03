package bunstore

import (
	"context"
	"database/sql"
	"errors"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type userRepo struct {
	db  *bun.DB
	idb bun.IDB
	tx  bool
}

func (r *userRepo) GetByID(ctx context.Context, id uuid.UUID) (*repo.User, error) {
	return getUserByIDOn(ctx, r.idb, id)
}

func getUserByIDOn(ctx context.Context, idb bun.IDB, id uuid.UUID) (*repo.User, error) {
	row := new(userRow)
	if err := idb.NewSelect().Model(row).Where("id = ?", id).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) GetByPhone(ctx context.Context, phone string) (*repo.User, error) {
	row := new(userRow)
	if err := r.idb.NewSelect().Model(row).Where("phone = ?", phone).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) GetByEmail(ctx context.Context, email string) (*repo.User, error) {
	row := new(userRow)
	if err := r.idb.NewSelect().Model(row).Where("lower(email) = lower(?)", email).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) Create(ctx context.Context, in *repo.CreateUserParams) (*repo.User, error) {
	if in == nil {
		return nil, errors.New("create user params is nil")
	}
	row := &userRow{
		Phone:        in.Phone,
		Email:        in.Email,
		PasswordHash: in.PasswordHash,
		Nickname:     in.Nickname,
		Avatar:       in.Avatar,
		Role:         in.Role,
	}
	err := r.idb.NewInsert().
		Model(row).
		Column("phone", "email", "password_hash", "nickname", "avatar", "role").
		Returning("*").
		Scan(ctx)
	if err != nil {
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) UpdatePassword(ctx context.Context, id uuid.UUID, passwordHash string) (*repo.User, error) {
	return r.updateUser(ctx, id, "password_hash = ?", passwordHash)
}

func (r *userRepo) UpdatePasswordIfUnchanged(ctx context.Context, id uuid.UUID, expectedHash, newHash string) (bool, error) {
	res, err := r.idb.NewUpdate().
		Model((*userRow)(nil)).
		Set("password_hash = ?", newHash).
		Set("updated_at = CURRENT_TIMESTAMP").
		Where("id = ?", id).
		Where("password_hash = ?", expectedHash).
		Exec(ctx)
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
	return updateUserOn(ctx, r.idb, id, "nickname = ?, avatar = ?", nickname, avatar)
}

func (r *userRepo) List(ctx context.Context, p *repo.ListUsersParams) ([]*repo.User, error) {
	if p == nil {
		return nil, errors.New("list users params is nil")
	}
	if p.Limit <= 0 {
		return []*repo.User{}, nil
	}

	rows := make([]*userRow, 0)
	q := r.idb.NewSelect().Model(&rows)
	applyUserFilters(q, p.Keyword, p.Status)
	err := q.Order("created_at DESC").
		Limit(int64(p.Limit)).
		Offset(int64(p.Offset)).
		Scan(ctx)
	if err != nil {
		return nil, wrapErr(err)
	}

	users := make([]*repo.User, 0, len(rows))
	for _, row := range rows {
		users = append(users, row.toRepo())
	}
	return users, nil
}

func (r *userRepo) Count(ctx context.Context, keyword, status string) (int64, error) {
	q := r.idb.NewSelect().Model((*userRow)(nil))
	applyUserFilters(q, keyword, status)
	n, err := q.Count(ctx)
	if err != nil {
		return 0, wrapErr(err)
	}
	return n, nil
}

// applyUserFilters 的 ILIKE 是 PostgreSQL 方言分支；MySQL 接入时改用 LIKE。
func applyUserFilters(q *bun.SelectQuery, keyword, status string) {
	if keyword != "" {
		pattern := "%" + keyword + "%"
		q.Where("(phone ILIKE ? OR email ILIKE ? OR nickname ILIKE ?)", pattern, pattern, pattern)
	}
	if status != "" {
		q.Where("status = ?", status)
	}
}

func (r *userRepo) UpdateRole(ctx context.Context, id uuid.UUID, role string) (*repo.User, error) {
	var updated *repo.User
	err := r.withAdminTx(ctx, func(idb bun.IDB) error {
		active, err := lockActiveAdminIDs(ctx, idb)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id]; isActiveAdmin && role != repo.RoleAdmin && len(active) == 1 {
			return repo.ErrLastAdmin
		}
		updated, err = updateUserOn(ctx, idb, id, "role = ?", role)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *userRepo) UpdateStatus(ctx context.Context, id uuid.UUID, status string) (*repo.User, error) {
	var updated *repo.User
	err := r.withAdminTx(ctx, func(idb bun.IDB) error {
		active, err := lockActiveAdminIDs(ctx, idb)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id]; isActiveAdmin && status != repo.StatusActive && len(active) == 1 {
			return repo.ErrLastAdmin
		}
		updated, err = updateUserOn(ctx, idb, id, "status = ?", status)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *userRepo) updateUser(ctx context.Context, id uuid.UUID, set string, args ...any) (*repo.User, error) {
	return updateUserOn(ctx, r.idb, id, set, args...)
}

func updateUserOn(ctx context.Context, idb bun.IDB, id uuid.UUID, set string, args ...any) (*repo.User, error) {
	row := new(userRow)
	err := idb.NewUpdate().
		Model(row).
		Set(set, args...).
		Set("updated_at = CURRENT_TIMESTAMP").
		Where("id = ?", id).
		Returning("*").
		Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return getUserByIDOn(ctx, idb, id)
	}
	if err != nil {
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}

// withAdminTx 在事务内串行化后台角色/状态变更；已在 WithUserOAuthTx 内时复用调用方事务。
func (r *userRepo) withAdminTx(ctx context.Context, fn func(bun.IDB) error) error {
	if r.tx {
		return fn(r.idb)
	}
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

// lockActiveAdminIDs 锁定全部 active admin 行并按 id 排序，返回其 id 集合。
// 锁顺序固定，避免两个并发管理操作以相反顺序加锁而互相等待。
func lockActiveAdminIDs(ctx context.Context, idb bun.IDB) (map[uuid.UUID]struct{}, error) {
	var ids []uuid.UUID
	err := idb.NewSelect().
		Model((*userRow)(nil)).
		Column("id").
		Where("role = ?", repo.RoleAdmin).
		Where("status = ?", repo.StatusActive).
		Order("id").
		For("UPDATE").
		Scan(ctx, &ids)
	if err != nil {
		return nil, err
	}

	active := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		active[id] = struct{}{}
	}
	return active, nil
}
