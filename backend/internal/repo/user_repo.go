package repo

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// CreateUserParams 创建用户入参。
type CreateUserParams struct {
	Phone        *string
	Email        *string
	PasswordHash *string
	Nickname     string
	Avatar       string
	Role         string
}

// UserListPosition 是最后一条已返回记录的完整排序键，时间保留数据库微秒精度。
type UserListPosition struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// ListUsersParams 后台用户列表查询入参。
// Keyword 为空时不做模糊匹配；Status 为空时不做状态过滤。
type ListUsersParams struct {
	Keyword string
	Status  string
	Limit   int32
	Offset  int32
	After   *UserListPosition // 非 nil 时只取严格排在此键之后的记录，不使用 Offset
}

// UserChange 是 UpdateRole/UpdateStatus 在同一事务内观察到的前后镜像。
// Before 在锁住目标行之后读取，与事务外预读相比没有「读到旧值再被别人改走」的窗口；
// After 是更新后按 id 回查的结果（ADR 0002 决策 3：Update 不回填，统一回查）。
type UserChange struct {
	Before *User
	After  *User
}

type UserRepo interface {
	GetByID(ctx context.Context, id uuid.UUID) (*User, error)
	GetByPhone(ctx context.Context, phone string) (*User, error)
	GetByEmail(ctx context.Context, email string) (*User, error)

	Create(ctx context.Context, params *CreateUserParams) (*User, error)
	UpdatePassword(ctx context.Context, id uuid.UUID, passwordHash string) (*User, error)
	// UpdatePasswordIfUnchanged 只在库内 hash 仍等于 expectedHash 时写入 newHash，返回是否更新。
	// 用于登录成功后的 bcrypt 升级（CAS）：并发的改密若已换掉 hash，这里必须放弃，
	// 否则会把旧密码的 hash 写回去，等于撤销用户刚做的改密。
	UpdatePasswordIfUnchanged(ctx context.Context, id uuid.UUID, expectedHash, newHash string) (bool, error)
	// UpdateProfile 只更新非 nil 字段；指向空串表示清空，两个 nil 只读取当前资料。
	UpdateProfile(ctx context.Context, id uuid.UUID, nickname, avatar *string) (*User, error)

	// 后台管理：列表按 created_at DESC, id DESC 排序。
	List(ctx context.Context, params *ListUsersParams) ([]*User, error)
	Count(ctx context.Context, keyword, status string) (int64, error)
	// UpdateRole 修改角色。若目标当前是最后一个 active admin，而 role 又不再是 admin，
	// 返回 ErrLastAdmin 且不做修改。规则在 repo 实现内通过锁定全部 active admin 行、
	// 在短事务中完成检查与更新，避免并发降权不同管理员造成写偏斜。
	// 返回值携带事务内的前后镜像，供调用方在 WithUserAuditTx 闭包内写审计。
	UpdateRole(ctx context.Context, id uuid.UUID, role string) (*UserChange, error)
	// UpdateStatus 修改状态。禁用最后一个 active admin 同样返回 ErrLastAdmin，
	// 与 UpdateRole 使用同一套 active admin 行锁串行化。
	UpdateStatus(ctx context.Context, id uuid.UUID, status string) (*UserChange, error)
}
