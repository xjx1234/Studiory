package bunstore

import (
	"context"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// todoRepo 不接事务：repo.Storage 没有 Todos 的事务入口
// （WithUserOAuthTx 只向回调暴露 Users/OAuth）。
type todoRepo struct {
	idb bun.IDB
	d   Dialect
}

var _ repo.TodoRepo = (*todoRepo)(nil)

// CountByUserID 无 not-found 语义，错误不包装（与 legacy 一致）。
func (r *todoRepo) CountByUserID(ctx context.Context, userID uuid.UUID) (int64, error) {
	return r.idb.NewSelect().
		Model((*todoRow)(nil)).
		Where("user_id = ?", userID).
		Count(ctx)
}

// ListByUserIDPaginated 用唯一 ID 打破创建时间并列，保持静态数据跨页顺序稳定。
func (r *todoRepo) ListByUserIDPaginated(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]repo.Todo, error) {
	return r.listByUserID(ctx, userID, nil, limit, offset)
}

// ListByUserIDCursor 只使用严格降序边界；不查总数，不依赖游标行仍存在。
func (r *todoRepo) ListByUserIDCursor(ctx context.Context, userID uuid.UUID, after *repo.ListPosition, limit int32) ([]repo.Todo, error) {
	return r.listByUserID(ctx, userID, after, limit, 0)
}

func (r *todoRepo) listByUserID(ctx context.Context, userID uuid.UUID, after *repo.ListPosition, limit, offset int32) ([]repo.Todo, error) {
	if limit <= 0 {
		return []repo.Todo{}, nil
	}
	rows := make([]*todoRow, 0)
	q := r.idb.NewSelect().Model(&rows).Where("user_id = ?", userID)
	if after != nil {
		r.d.seekCreatedAtID(q, *after)
	} else if offset > 0 {
		q.Offset(int64(offset))
	}
	err := q.Order("created_at DESC", "id DESC").Limit(int64(limit)).Scan(ctx)
	if err != nil {
		return nil, err
	}

	todos := make([]repo.Todo, 0, len(rows))
	for _, row := range rows {
		todos = append(todos, *row.toRepo())
	}
	return todos, nil
}

func (r *todoRepo) GetByIDAndUserID(ctx context.Context, id, userID uuid.UUID) (*repo.Todo, error) {
	return getTodoByIDAndUserIDOn(ctx, r.idb, r.d, id, userID)
}

func getTodoByIDAndUserIDOn(ctx context.Context, idb bun.IDB, d Dialect, id, userID uuid.UUID) (*repo.Todo, error) {
	row := new(todoRow)
	if err := idb.NewSelect().
		Model(row).
		Where("id = ?", id).
		Where("user_id = ?", userID).
		Limit(1).
		Scan(ctx); err != nil {
		return nil, wrapErr(d, err)
	}
	return row.toRepo(), nil
}

// Create 统一写路径：客户端 UUID + 显式列，created_at/updated_at 交给库默认
// （ADR 0002 决策 3）。回查带 user_id 守卫，与 legacy MySQL 一致。
func (r *todoRepo) Create(ctx context.Context, userID uuid.UUID, title string) (*repo.Todo, error) {
	row := &todoRow{ID: uuid.New(), UserID: userID, Title: title}
	_, err := r.idb.NewInsert().
		Model(row).
		Column("id", "user_id", "title").
		Exec(ctx)
	if err != nil {
		return nil, wrapErr(r.d, err)
	}
	return getTodoByIDAndUserIDOn(ctx, r.idb, r.d, row.ID, userID)
}

// Update 是部分更新（PATCH）：只 SET 非 nil 的列，始终推进 updated_at。
//
// 以前是全量覆盖，调用方漏传字段时存储层会把零值写回去——客户端只想改标题，
// done 却被静默重置为 false。已提供的字段才进 SET 列表，避免这个错误。
// RowsAffected 不参与判断：值未变化的 no-op 更新也必须通过回查返回行；
// 回查带 user_id 守卫，跨用户更新映射 ErrNotFound。
func (r *todoRepo) Update(ctx context.Context, id, userID uuid.UUID, title *string, done *bool) (*repo.Todo, error) {
	q := r.idb.NewUpdate().
		Model((*todoRow)(nil)).
		Set("updated_at = "+r.d.updatedAtExpr()).
		Where("id = ?", id).
		Where("user_id = ?", userID)
	if title != nil {
		q = q.Set("title = ?", *title)
	}
	if done != nil {
		q = q.Set("done = ?", *done)
	}
	if _, err := q.Exec(ctx); err != nil {
		return nil, wrapErr(r.d, err)
	}
	return getTodoByIDAndUserIDOn(ctx, r.idb, r.d, id, userID)
}

// Delete 按 RowsAffected 判不存在（ADR 0002 决策 3：仅 CAS/DELETE 用 RowsAffected）。
func (r *todoRepo) Delete(ctx context.Context, id, userID uuid.UUID) error {
	res, err := r.idb.NewDelete().
		Model((*todoRow)(nil)).
		Where("id = ?", id).
		Where("user_id = ?", userID).
		Exec(ctx)
	if err != nil {
		return wrapErr(r.d, err)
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
