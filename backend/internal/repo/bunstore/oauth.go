package bunstore

import (
	"context"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type oauthRepo struct {
	idb bun.IDB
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
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}

func (r *oauthRepo) CreateOAuth(ctx context.Context, userID uuid.UUID, provider, openID string) (*repo.UserOAuth, error) {
	row := &oauthRow{
		UserID:   userID,
		Provider: provider,
		OpenID:   openID,
	}
	err := r.idb.NewInsert().
		Model(row).
		Column("user_id", "provider", "open_id").
		Returning("*").
		Scan(ctx)
	if err != nil {
		return nil, wrapErr(err)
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
		return nil, wrapErr(err)
	}
	return row.toRepo(), nil
}
