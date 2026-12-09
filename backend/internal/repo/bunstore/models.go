package bunstore

import (
	"encoding/json"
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

// auditRow 只用于 INSERT（审计为 append-only，读回由 conformance 直连 SQL）。
// type:jsonb 会参与 DML 编码（bun FieldAppender 走 AppendJSONValue 再内联），
// 因此字段必须是 json.RawMessage：string/[]byte 会被再编码成 JSON 字符串
// （后者还是 base64）。MySQL 方言的 AppendJSON 支持由 T3-1 spike 验证。
// 将来若补 bun 读路径，注意 Scan 与写入各是一套编码器，须分别验证，不能只靠写入用例。
type auditRow struct {
	bun.BaseModel `bun:"table:admin_audit_logs,alias:a"`

	ID          uuid.UUID       `bun:"id,pk"`
	OperatorID  *uuid.UUID      `bun:"operator_id"`
	TargetID    *uuid.UUID      `bun:"target_id"`
	Action      string          `bun:"action"`
	BeforeValue json.RawMessage `bun:"before_value,type:jsonb"`
	AfterValue  json.RawMessage `bun:"after_value,type:jsonb"`
	CreatedAt   time.Time       `bun:"created_at"`
}

type todoRow struct {
	bun.BaseModel `bun:"table:todos,alias:t"`

	ID        uuid.UUID `bun:"id,pk"`
	UserID    uuid.UUID `bun:"user_id"`
	Title     string    `bun:"title"`
	Done      bool      `bun:"done"`
	CreatedAt time.Time `bun:"created_at"`
	UpdatedAt time.Time `bun:"updated_at"`
}

func (r *todoRow) toRepo() *repo.Todo {
	return &repo.Todo{
		ID:        r.ID,
		UserID:    r.UserID,
		Title:     r.Title,
		Done:      r.Done,
		CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt,
	}
}
