package repo

import (
	"context"

	"github.com/google/uuid"
)

type TodoRepo interface {
	CountByUserID(ctx context.Context, userID uuid.UUID) (int64, error)
	ListByUserIDPaginated(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]Todo, error)
	ListByUserIDCursor(ctx context.Context, userID uuid.UUID, after *ListPosition, limit int32) ([]Todo, error)
	GetByIDAndUserID(ctx context.Context, id, userID uuid.UUID) (*Todo, error)
	Create(ctx context.Context, userID uuid.UUID, title string) (*Todo, error)
	// Update 是部分更新（PATCH）：nil 表示该字段未提供、保持原值；
	// 两者都为 nil 时只推进 updated_at。
	Update(ctx context.Context, id, userID uuid.UUID, title *string, done *bool) (*Todo, error)
	Delete(ctx context.Context, id, userID uuid.UUID) error
}
