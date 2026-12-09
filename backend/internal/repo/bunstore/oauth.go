package bunstore

import (
	"context"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type oauthRepo struct {
	idb bun.IDB
	d   Dialect
}

func (r *oauthRepo) GetOAuth(ctx context.Context, provider, openID string) (*repo.UserOAuth, error) {
	row := new(oauthRow)
	err := r.idb.NewSelect().
		Model(row).
		Where("provider = ?", provider).
		Where("open_id = ?", openID).
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, wrapErr(r.d, err)
	}
	return row.toRepo(), nil
}

// CreateOAuth 统一写路径：客户端 UUID + 显式列，插入后按 id 回查（ADR 0002 决策 3）。
func (r *oauthRepo) CreateOAuth(ctx context.Context, userID uuid.UUID, provider, openID string) (*repo.UserOAuth, error) {
	row := &oauthRow{
		ID:       uuid.New(),
		UserID:   userID,
		Provider: provider,
		OpenID:   openID,
	}
	_, err := r.idb.NewInsert().
		Model(row).
		Column("id", "user_id", "provider", "open_id").
		Exec(ctx)
	if err != nil {
		return nil, wrapErr(r.d, err)
	}
	return getOAuthByIDOn(ctx, r.idb, r.d, row.ID)
}

func getOAuthByIDOn(ctx context.Context, idb bun.IDB, d Dialect, id uuid.UUID) (*repo.UserOAuth, error) {
	row := new(oauthRow)
	if err := idb.NewSelect().Model(row).Where("id = ?", id).Limit(1).Scan(ctx); err != nil {
		return nil, wrapErr(d, err)
	}
	return row.toRepo(), nil
}

func (r *oauthRepo) GetUserByOAuth(ctx context.Context, provider, openID string) (*repo.User, error) {
	row := new(userRow)
	err := r.idb.NewSelect().
		Model(row).
		Join("JOIN user_oauth AS o ON o.user_id = u.id").
		Where("o.provider = ?", provider).
		Where("o.open_id = ?", openID).
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, wrapErr(r.d, err)
	}
	return row.toRepo(), nil
}
