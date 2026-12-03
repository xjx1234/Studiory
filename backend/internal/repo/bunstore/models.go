package bunstore

import (
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type userRow struct {
	bun.BaseModel `bun:"table:users,alias:u"`

	ID           uuid.UUID `bun:"id,pk"`
	Phone        *string   `bun:"phone"`
	Email        *string   `bun:"email"`
	PasswordHash *string   `bun:"password_hash"`
	Nickname     string    `bun:"nickname"`
	Avatar       string    `bun:"avatar"`
	Role         string    `bun:"role"`
	Status       string    `bun:"status"`
	CreatedAt    time.Time `bun:"created_at"`
	UpdatedAt    time.Time `bun:"updated_at"`
}

func (r *userRow) toRepo() *repo.User {
	return &repo.User{
		ID:           r.ID,
		Phone:        r.Phone,
		Email:        r.Email,
		PasswordHash: r.PasswordHash,
		Nickname:     r.Nickname,
		Avatar:       r.Avatar,
		Role:         r.Role,
		Status:       r.Status,
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
	}
}

type oauthRow struct {
	bun.BaseModel `bun:"table:user_oauth,alias:o"`

	ID        uuid.UUID `bun:"id,pk"`
	UserID    uuid.UUID `bun:"user_id"`
	Provider  string    `bun:"provider"`
	OpenID    string    `bun:"open_id"`
	CreatedAt time.Time `bun:"created_at"`
}

func (r *oauthRow) toRepo() *repo.UserOAuth {
	return &repo.UserOAuth{
		ID:        r.ID,
		UserID:    r.UserID,
		Provider:  r.Provider,
		OpenID:    r.OpenID,
		CreatedAt: r.CreatedAt,
	}
}
