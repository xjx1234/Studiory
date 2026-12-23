package bunstore

import (
	"context"
	"errors"
	"strings"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type userRepo struct {
	db  *bun.DB
	idb bun.IDB
	tx  bool
	d   Dialect
}

func (r *userRepo) GetByID(ctx context.Context, id uuid.UUID) (*repo.User, error) {
	return getUserByIDOn(ctx, r.idb, r.d, id)
}

func getUserByIDOn(ctx context.Context, idb bun.IDB, d Dialect, id uuid.UUID) (*repo.User, error) {
	row := new(userRow)
	if err := idb.NewSelect().Model(row).Where("id = ?", id).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(d, err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) GetByPhone(ctx context.Context, phone string) (*repo.User, error) {
	row := new(userRow)
	if err := r.idb.NewSelect().Model(row).Where("phone = ?", phone).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(r.d, err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) GetByEmail(ctx context.Context, email string) (*repo.User, error) {
	row := new(userRow)
	if err := r.idb.NewSelect().Model(row).Where(r.d.ciEqCond("email"), email).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(r.d, err)
	}
	return row.toRepo(), nil
}

func (r *userRepo) Create(ctx context.Context, in *repo.CreateUserParams) (*repo.User, error) {
	if in == nil {
		return nil, errors.New("create user params is nil")
	}
	row := &userRow{
		ID:           uuid.New(),
		Phone:        in.Phone,
		Email:        in.Email,
		PasswordHash: in.PasswordHash,
		Nickname:     in.Nickname,
		Avatar:       in.Avatar,
		Role:         in.Role,
	}
	_, err := r.idb.NewInsert().
		Model(row).
		Column("id", "phone", "email", "password_hash", "nickname", "avatar", "role").
		Exec(ctx)
	if err != nil {
		return nil, wrapErr(r.d, err)
	}
	return getUserByIDOn(ctx, r.idb, r.d, row.ID)
}

func (r *userRepo) UpdatePassword(ctx context.Context, id uuid.UUID, passwordHash string) (*repo.User, error) {
	return r.updateUser(ctx, id, "password_hash = ?", passwordHash)
}

func (r *userRepo) UpdatePasswordIfUnchanged(ctx context.Context, id uuid.UUID, expectedHash, newHash string) (bool, error) {
	res, err := r.idb.NewUpdate().
		Model((*userRow)(nil)).
		Set("password_hash = ?", newHash).
		Set("updated_at = "+r.d.updatedAtExpr()).
		Where("id = ?", id).
		Where("password_hash = ?", expectedHash).
		Exec(ctx)
	if err != nil {
		return false, wrapErr(r.d, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *userRepo) UpdateProfile(ctx context.Context, id uuid.UUID, nickname, avatar *string) (*repo.User, error) {
	switch {
	case nickname != nil && avatar != nil:
		return r.updateUser(ctx, id, "nickname = ?, avatar = ?", *nickname, *avatar)
	case nickname != nil:
		return r.updateUser(ctx, id, "nickname = ?", *nickname)
	case avatar != nil:
		return r.updateUser(ctx, id, "avatar = ?", *avatar)
	default:
		return r.GetByID(ctx, id)
	}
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
	applyUserFilters(q, r.d, p.Keyword, p.Status)
	if p.After != nil {
		r.d.seekCreatedAtID(q, *p.After)
	} else if p.Offset > 0 {
		q.Offset(int64(p.Offset))
	}
	err := q.Order("created_at DESC", "id DESC").Limit(int64(p.Limit)).Scan(ctx)
	if err != nil {
		return nil, wrapErr(r.d, err)
	}

	users := make([]*repo.User, 0, len(rows))
	for _, row := range rows {
		users = append(users, row.toRepo())
	}
	return users, nil
}

func (r *userRepo) Count(ctx context.Context, keyword, status string) (int64, error) {
	q := r.idb.NewSelect().Model((*userRow)(nil))
	applyUserFilters(q, r.d, keyword, status)
	n, err := q.Count(ctx)
	if err != nil {
		return 0, wrapErr(r.d, err)
	}
	return n, nil
}

// applyUserFilters 的模糊匹配算子由 dialect 提供（PG ILIKE / MySQL LIKE）。
// 关键字必须先转义 \ % _ 再拼 %pattern%：否则用户输入的 % 会退化成
// 「匹配任意内容」（全表扫描），_ 会变成单字符通配，得到非预期命中。
//
// 性能：三列 OR 的前后双 % 匹配无法走 btree 索引。用户表量级到十万级以后，
// PG 侧可考虑对 phone/email/nickname 建 pg_trgm GIN 索引（需评估写放大与库版本）。
func applyUserFilters(q *bun.SelectQuery, d Dialect, keyword, status string) {
	if keyword != "" {
		pattern := likePattern(keyword)
		op := d.likeOp()
		escape := d.likeEscapeClause()
		q.Where("(phone "+op+" ?"+escape+" OR email "+op+" ?"+escape+" OR nickname "+op+" ?"+escape+")",
			pattern, pattern, pattern)
	}
	if status != "" {
		q.Where("status = ?", status)
	}
}

// likeEscapeReplacer 把 LIKE 元字符替换为字面量（转义符固定为反斜杠，
// 与 dialect.likeEscapeClause 的 ESCAPE 子句对应）。
var likeEscapeReplacer = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// likePattern 返回转义后的「包含匹配」模式（%keyword%）。
func likePattern(keyword string) string {
	return "%" + likeEscapeReplacer.Replace(keyword) + "%"
}

// UpdateRole/UpdateStatus 的锁顺序固定为：批量锁 active admin（按 id 排序）
// → 锁目标行 → 守卫检查 → 更新。目标若本身是 active admin，已在上一步被锁，
// 这里再次 FOR UPDATE 是重入；反序（先目标后批量）会与并发互降的主键顺序
// 相反，在无重试的 PG 上直接 40P01 死锁（ADR 0003）。
func (r *userRepo) UpdateRole(ctx context.Context, id uuid.UUID, role string) (*repo.UserChange, error) {
	var change *repo.UserChange
	err := r.withAdminTx(ctx, func(txCtx context.Context, idb bun.IDB) error {
		active, err := lockActiveAdminIDs(txCtx, idb)
		if err != nil {
			return err
		}
		before, err := getUserByIDForUpdateOn(txCtx, idb, r.d, id)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id]; isActiveAdmin && role != repo.RoleAdmin && len(active) == 1 {
			return repo.ErrLastAdmin
		}
		after, err := updateUserOn(txCtx, idb, r.d, id, "role = ?", role)
		if err != nil {
			return err
		}
		change = &repo.UserChange{Before: before, After: after}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return change, nil
}

func (r *userRepo) UpdateStatus(ctx context.Context, id uuid.UUID, status string) (*repo.UserChange, error) {
	var change *repo.UserChange
	err := r.withAdminTx(ctx, func(txCtx context.Context, idb bun.IDB) error {
		active, err := lockActiveAdminIDs(txCtx, idb)
		if err != nil {
			return err
		}
		before, err := getUserByIDForUpdateOn(txCtx, idb, r.d, id)
		if err != nil {
			return err
		}
		if _, isActiveAdmin := active[id]; isActiveAdmin && status != repo.StatusActive && len(active) == 1 {
			return repo.ErrLastAdmin
		}
		after, err := updateUserOn(txCtx, idb, r.d, id, "status = ?", status)
		if err != nil {
			return err
		}
		change = &repo.UserChange{Before: before, After: after}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return change, nil
}

func (r *userRepo) updateUser(ctx context.Context, id uuid.UUID, set string, args ...any) (*repo.User, error) {
	return updateUserOn(ctx, r.idb, r.d, id, set, args...)
}

// getUserByIDForUpdateOn 锁定目标行并读回当前值（事务内 before 镜像）。
// 用行锁读而不是普通读，保证 before 与随后的 update 之间不会插入第三方写入；
// id 唯一，不需要 Limit。
func getUserByIDForUpdateOn(ctx context.Context, idb bun.IDB, d Dialect, id uuid.UUID) (*repo.User, error) {
	row := new(userRow)
	if err := idb.NewSelect().Model(row).Where("id = ?", id).For("UPDATE").Scan(ctx); err != nil {
		return nil, wrapErr(d, err)
	}
	return row.toRepo(), nil
}

// updateUserOn 统一写路径：Exec 后按 id 回查（ADR 0002 决策 3）。
// RowsAffected == 0 不判 not found——值未变化的 no-op 更新必须返回行。
func updateUserOn(ctx context.Context, idb bun.IDB, d Dialect, id uuid.UUID, set string, args ...any) (*repo.User, error) {
	_, err := idb.NewUpdate().
		Model((*userRow)(nil)).
		Set(set, args...).
		Set("updated_at = "+d.updatedAtExpr()).
		Where("id = ?", id).
		Exec(ctx)
	if err != nil {
		return nil, wrapErr(d, err)
	}
	return getUserByIDOn(ctx, idb, d, id)
}

// withAdminTx 在事务内串行化后台角色/状态变更；已在 WithUserOAuthTx 内时复用调用方事务。
// 隔离级别与重试策略由 dialect 提供；fn 收到事务 ctx，事务内操作必须使用它
// （runTx 实现可能派生 ctx，外层 ctx 不保证对事务生效）。
func (r *userRepo) withAdminTx(ctx context.Context, fn func(context.Context, bun.IDB) error) error {
	if r.tx {
		return fn(ctx, r.idb)
	}
	return r.d.runTx(ctx, r.db, func(txCtx context.Context, tx bun.Tx) error {
		return fn(txCtx, tx)
	})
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
