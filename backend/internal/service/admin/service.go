// Package adminservice 提供后台用户管理能力（列表 / 详情 / 改角色 / 启用禁用）。
// 作为脚手架示例，演示如何基于 RBAC 在 admin 路由下编写管理类业务。
package adminservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"backend/internal/repo"
	baseservice "backend/internal/service"
	"backend/internal/service/domainerr"
	"backend/internal/session"
	"backend/pkg/pagination"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// 写入 admin_audit_logs 的 action 取值；按 action 过滤即可还原某类管理操作的历史。
const (
	AuditActionUpdateRole = "user.role.update"
	AuditActionSetStatus  = "user.status.update"
)

// 审计写入失败原因（指标 admin_audit_write_failed_total 的 reason 维度，必须是有限集合）。
const (
	auditFailInvalidActor = "invalid_actor"
	auditFailCreate       = "create_failed"
)

// errAuditWrite 标记「业务变更已成功、审计写入失败」：闭包据此返回错误触发回滚，
// 事务执行器返回后按 errors.Is 识别并只上报一次 create_failed 指标
// （MySQL 方言对 1213 会整事务重试，不能把指标写在闭包里）。
var errAuditWrite = errors.New("audit write failed")

// UserItem 后台用户视图（对外输出结构）。
type UserItem struct {
	ID        string `json:"id"`
	Phone     string `json:"phone,omitempty"`
	Email     string `json:"email,omitempty"`
	Nickname  string `json:"nickname"`
	Avatar    string `json:"avatar"`
	Role      string `json:"role"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	// SessionsRevoked 仅在「改角色 / 禁用」的响应中出现（omitempty）：
	// true=旧会话与 access token 已吊销；false=更新已生效但吊销未完成（Redis 异常）。
	SessionsRevoked *bool `json:"sessions_revoked,omitempty"`
}

// ListInput 用户列表查询入参。
type ListInput struct {
	Keyword string
	Status  string
}

// Service 定义后台用户管理业务入口。
//
// 错误一律返回 domainerr（Code + cause），不感知 HTTP 状态码与 i18n；
// 映射集中在 internal/http/errors.go（ADR 0004）。
type Service interface {
	ListUsers(ctx context.Context, in ListInput, page pagination.Query) (pagination.List[UserItem], error)
	GetUser(ctx context.Context, userID string) (*UserItem, error)
	UpdateRole(ctx context.Context, actingUserID, targetUserID, role string) (*UserItem, error)
	SetStatus(ctx context.Context, actingUserID, targetUserID, status string) (*UserItem, error)
}

// AuditObserver 记录审计写入失败，用于指标与告警（由 metrics 包实现）。
type AuditObserver interface {
	ObserveAuditWriteFailed(reason string)
}

type adminServiceImpl struct {
	baseservice.LogSupport

	users         repo.UserRepo
	txRunner      repo.UserAuditTxRunner
	auditObserver AuditObserver
	sessions      *session.Store
	rdb           redis.UniversalClient
	keyPrefix     string
	accessTTL     time.Duration
}

type Option func(*adminServiceImpl)

// New 创建 AdminService。
func New(users repo.UserRepo, opts ...Option) Service {
	s := &adminServiceImpl{users: users}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func WithLogger(logger *zap.Logger) Option {
	return func(s *adminServiceImpl) {
		s.SetLogger(logger)
	}
}

// WithSessionStore 注入会话存储，禁用用户时吊销全部 session。
func WithSessionStore(store *session.Store) Option {
	return func(s *adminServiceImpl) {
		s.sessions = store
	}
}

// WithUserAuditTxRunner 注入「用户变更 + 审计」同事务执行器（ADR 0003）。
// 改角色/改状态必须与审计同事务（fail-closed）；生产装配必注入（app.go），
// 未注入时管理写操作直接拒绝，不会静默跳过审计。
func WithUserAuditTxRunner(runner repo.UserAuditTxRunner) Option {
	return func(s *adminServiceImpl) {
		s.txRunner = runner
	}
}

// WithAuditObserver 注入审计写入失败观察者（指标）；未注入时不记录指标。
func WithAuditObserver(o AuditObserver) Option {
	return func(s *adminServiceImpl) {
		s.auditObserver = o
	}
}

// WithRevokeSupport 注入 Redis，禁用用户后立即吊销其旧 access token。
func WithRevokeSupport(rdb redis.UniversalClient, keyPrefix string, accessTTL time.Duration) Option {
	return func(s *adminServiceImpl) {
		s.rdb = rdb
		s.keyPrefix = keyPrefix
		s.accessTTL = accessTTL
	}
}

func (s *adminServiceImpl) ListUsers(ctx context.Context, in ListInput, page pagination.Query) (pagination.List[UserItem], error) {
	var empty pagination.List[UserItem]

	if in.Status != "" && !isValidStatus(in.Status) {
		return empty, domainerr.New(domainerr.CodeInvalidArgument, "invalid status filter")
	}

	total, err := s.users.Count(ctx, in.Keyword, in.Status)
	if err != nil {
		s.LogInternal(ctx, "ListUsers count", err)
		return empty, domainerr.Wrap(domainerr.CodeInternal, "list users: count", err)
	}

	rows, err := s.users.List(ctx, &repo.ListUsersParams{
		Keyword: in.Keyword,
		Status:  in.Status,
		Limit:   page.LimitInt32(),
		Offset:  page.OffsetInt32(),
	})
	if err != nil {
		s.LogInternal(ctx, "ListUsers list", err)
		return empty, domainerr.Wrap(domainerr.CodeInternal, "list users", err)
	}

	items := make([]UserItem, 0, len(rows))
	for _, u := range rows {
		items = append(items, toUserItem(u))
	}
	return pagination.NewList(items, page, total), nil
}

func (s *adminServiceImpl) GetUser(ctx context.Context, userID string) (*UserItem, error) {
	id, err := baseservice.ParseUUIDError(userID)
	if err != nil {
		return nil, err
	}

	user, err := s.users.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, domainerr.Wrap(domainerr.CodeNotFound, "user not found", err)
		}
		s.LogInternal(ctx, "GetUser lookup", err, baseservice.UserIDField(userID))
		return nil, domainerr.Wrap(domainerr.CodeInternal, "get user", err)
	}

	item := toUserItem(user)
	return &item, nil
}

func (s *adminServiceImpl) UpdateRole(ctx context.Context, actingUserID, targetUserID, role string) (*UserItem, error) {
	if !isValidRole(role) {
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "invalid role")
	}
	id, err := baseservice.ParseUUIDError(targetUserID)
	if err != nil {
		return nil, err
	}
	// 不允许管理员修改自己的角色，避免自我降权后失去管理入口。
	// 使用 EqualFold 防止 UUID 大小写差异绕过保护。
	if strings.EqualFold(actingUserID, targetUserID) {
		return nil, domainerr.New(domainerr.CodeCannotModifySelf, "cannot change own role")
	}
	actorID, err := s.parseActor(ctx, actingUserID)
	if err != nil {
		return nil, err
	}

	// 变更与审计同事务（ADR 0003）：审计写失败即回滚，接口返回 500。
	// before 来自事务内锁定读，不再有事务外预读被并发改走的窗口。
	var change *repo.UserChange
	err = s.runUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo) error {
		c, err := users.UpdateRole(ctx, id, role)
		if err != nil {
			return err
		}
		if err := writeAudit(ctx, audit, actorID, id, AuditActionUpdateRole,
			map[string]string{"role": c.Before.Role},
			map[string]string{"role": c.After.Role},
		); err != nil {
			return err
		}
		change = c
		return nil
	})
	if err != nil {
		return nil, s.mapTxError(ctx, "UpdateRole", err, targetUserID, actingUserID)
	}

	// 角色变更后立即吊销该用户所有旧 access token，使旧角色即时失效。
	// 与 SetStatus 禁用行为保持一致：权限变更必须立即生效，
	// 否则被降权用户的旧 token 在剩余 TTL 内仍携带旧 role。
	// 吊销在提交之后执行（不能放闭包内：MySQL 1213 重试会重复执行）；
	// 吊销失败也要在响应里说明，避免调用方误以为权限已即时收回。
	revoked := s.revokeAccessTokens(ctx, targetUserID)

	item := toUserItem(change.After)
	item.SessionsRevoked = &revoked
	return &item, nil
}

func (s *adminServiceImpl) SetStatus(ctx context.Context, actingUserID, targetUserID, status string) (*UserItem, error) {
	if !isValidStatus(status) {
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "invalid status")
	}
	id, err := baseservice.ParseUUIDError(targetUserID)
	if err != nil {
		return nil, err
	}
	// 不允许管理员禁用自己，避免把自己锁在系统外。
	// 使用 EqualFold 防止 UUID 大小写差异绕过保护。
	if strings.EqualFold(actingUserID, targetUserID) && status == repo.StatusDisabled {
		return nil, domainerr.New(domainerr.CodeCannotModifySelf, "cannot disable own account")
	}
	actorID, err := s.parseActor(ctx, actingUserID)
	if err != nil {
		return nil, err
	}

	// 变更与审计同事务（ADR 0003），语义与 UpdateRole 一致。
	var change *repo.UserChange
	err = s.runUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo) error {
		c, err := users.UpdateStatus(ctx, id, status)
		if err != nil {
			return err
		}
		if err := writeAudit(ctx, audit, actorID, id, AuditActionSetStatus,
			map[string]string{"status": c.Before.Status},
			map[string]string{"status": c.After.Status},
		); err != nil {
			return err
		}
		change = c
		return nil
	})
	if err != nil {
		return nil, s.mapTxError(ctx, "SetStatus", err, targetUserID, actingUserID)
	}

	// 禁用后立即吊销该用户所有旧 access token，使其当前会话即时失效。
	item := toUserItem(change.After)
	if status == repo.StatusDisabled {
		revoked := s.revokeAccessTokens(ctx, targetUserID)
		item.SessionsRevoked = &revoked
	}
	return &item, nil
}

// revokeAccessTokens 吊销指定用户的会话与 access token，返回是否全部成功。
// 任一存储写失败都会把结果标记为 false，由调用方在响应中告知「吊销未完成」。
func (s *adminServiceImpl) revokeAccessTokens(ctx context.Context, userID string) bool {
	// 吊销键必须和中间件读取的那把完全一致：路径参数允许大写/`{}`/`urn:uuid:` 形式，
	// 而读取方用的是 JWT 里的 canonical uid。不归一化等于写了一把没人读的键——
	// 接口返回 200，旧 token 却在剩余 TTL 内继续可用。
	userID = baseservice.CanonicalUserID(userID)
	ok := true

	if s.sessions != nil {
		if err := s.sessions.RevokeAll(ctx, userID); err != nil {
			ok = false
			s.LogInternal(ctx, "revoke all sessions", err, baseservice.UserIDField(userID))
		}
	}
	if s.rdb == nil {
		return ok
	}
	revokeKey := fmt.Sprintf("%s:revoke:uid:%s", s.keyPrefix, userID)
	if err := s.rdb.Set(ctx, revokeKey, time.Now().Unix(), s.accessTTL).Err(); err != nil {
		ok = false
		s.LogInternal(ctx, "revoke access tokens", err, baseservice.UserIDField(userID))
	}
	return ok
}

// parseActor 在开启事务前解析操作者 ID：审计不允许出现 operator 缺失的变更，
// 解析失败直接拒绝操作（不写审计、不动业务数据）。
func (s *adminServiceImpl) parseActor(ctx context.Context, actingUserID string) (uuid.UUID, error) {
	actorID, err := uuid.Parse(baseservice.CanonicalUserID(actingUserID))
	if err != nil {
		s.observeAuditWriteFailed(auditFailInvalidActor)
		s.LogInternal(ctx, "invalid actor id", err,
			baseservice.ActorUserIDField(actingUserID),
		)
		return uuid.Nil, domainerr.Wrap(domainerr.CodeInternal, "invalid actor id", err)
	}
	return actorID, nil
}

// runUserAuditTx 统一守卫同事务执行器未装配：管理写操作不能在没有审计事务通道时执行，
// 缺装配必须响亮失败，而不是静默跳过审计。
func (s *adminServiceImpl) runUserAuditTx(ctx context.Context, fn func(repo.UserRepo, repo.AdminAuditRepo) error) error {
	if s.txRunner == nil {
		return errors.New("UserAuditTxRunner 未装配：管理写操作必须与审计同事务")
	}
	return s.txRunner.WithUserAuditTx(ctx, fn)
}

// writeAudit 在 WithUserAuditTx 闭包内写审计；失败同时包装 errAuditWrite（触发
// fail-closed 回滚判定）与底层错误（双 %w）：底层错误链必须保留，方言层才能
// errors.As 识别审计 INSERT 自身的 1213 并整事务重试（ADR 0003 决策 4）。
func writeAudit(ctx context.Context, audit repo.AdminAuditRepo, actorID, targetID uuid.UUID, action string, before, after map[string]string) error {
	entry := &repo.AdminAuditLog{
		OperatorID: &actorID,
		TargetID:   &targetID,
		Action:     action,
		Before:     before,
		After:      after,
	}
	if err := audit.Create(ctx, entry); err != nil {
		return fmt.Errorf("%w: %w", errAuditWrite, err)
	}
	return nil
}

// mapTxError 把事务执行错误映射为对外错误码。
// ErrNotFound/ErrLastAdmin 是业务拒绝，不上报审计失败指标；
// errAuditWrite 表示审计失败已回滚变更（fail-closed），上报一次 create_failed 并返回 500。
func (s *adminServiceImpl) mapTxError(ctx context.Context, op string, err error, targetUserID, actingUserID string) error {
	switch {
	case errors.Is(err, repo.ErrNotFound):
		return domainerr.Wrap(domainerr.CodeNotFound, "user not found", err)
	case errors.Is(err, repo.ErrLastAdmin):
		// 守卫在仓储层事务内完成：锁定全部 active admin 后再检查/更新。
		return domainerr.Wrap(domainerr.CodeLastAdmin, "last active admin", err)
	case errors.Is(err, errAuditWrite):
		s.observeAuditWriteFailed(auditFailCreate)
		s.LogInternal(ctx, op+": audit write failed, change rolled back", err,
			baseservice.UserIDField(targetUserID),
			baseservice.ActorUserIDField(actingUserID),
		)
		return domainerr.Wrap(domainerr.CodeInternal, op+": audit write failed", err)
	}
	s.LogInternal(ctx, op, err,
		baseservice.UserIDField(targetUserID),
		baseservice.ActorUserIDField(actingUserID),
	)
	return domainerr.Wrap(domainerr.CodeInternal, op, err)
}

// observeAuditWriteFailed 上报审计失败指标；metrics 关闭时 observer 为 nil。
func (s *adminServiceImpl) observeAuditWriteFailed(reason string) {
	if s.auditObserver != nil {
		s.auditObserver.ObserveAuditWriteFailed(reason)
	}
}

func isValidRole(role string) bool {
	return role == repo.RoleAdmin || role == repo.RoleUser
}

func isValidStatus(status string) bool {
	return status == repo.StatusActive || status == repo.StatusDisabled
}

func toUserItem(u *repo.User) UserItem {
	item := UserItem{
		ID:        u.ID.String(),
		Nickname:  u.Nickname,
		Avatar:    u.Avatar,
		Role:      u.Role,
		Status:    u.Status,
		CreatedAt: u.CreatedAt.Format(time.RFC3339),
		UpdatedAt: u.UpdatedAt.Format(time.RFC3339),
	}
	if u.Phone != nil {
		item.Phone = *u.Phone
	}
	if u.Email != nil {
		item.Email = *u.Email
	}
	return item
}
