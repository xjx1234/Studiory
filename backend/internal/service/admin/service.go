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
	"backend/pkg/pagination"

	"github.com/google/uuid"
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
	// true=旧会话与 access token 已吊销；false=更新已生效但吊销未完成（Redis 异常），
	// 已登记到 pending_session_revocations，由后台补偿器持续重试，进程重启也不丢。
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
	ListUsersByCursor(ctx context.Context, in ListInput, cursor string, size int) (CursorPage, error)
	GetUser(ctx context.Context, userID string) (*UserItem, error)
	UpdateRole(ctx context.Context, actingUserID, targetUserID, role string) (*UserItem, error)
	SetStatus(ctx context.Context, actingUserID, targetUserID, status string) (*UserItem, error)
	// Authorize 以数据库为准解析用户当前角色，供敏感路由每次请求校验（ADR 0006）。
	// 账号不存在或已禁用返回错误；DB 故障返回 CodeInternal，调用方必须拒绝请求。
	Authorize(ctx context.Context, userID string) (string, error)
}

// SessionRevoker 按固定边界吊销用户的会话与已签发 access token
// （由 internal/revocation.Revoker 实现）。返回 error 表示吊销未完成，调用方应保留
// outbox 行等待补偿；边界必须来自任务快照，不能用执行时刻。
type SessionRevoker interface {
	RevokeUser(ctx context.Context, userID string, boundary time.Time) error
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
	revoker       SessionRevoker
	pending       repo.PendingRevocationRepo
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

// WithSessionRevoker 注入吊销组件：改角色/禁用提交后立即吊销旧会话与 access token；
// 吊销失败时 outbox 行保留，由后台补偿器重试（ADR 0006）。
// 生产装配必注入（app.go）；未注入时写操作仍成功，但响应恒为 sessions_revoked=false。
func WithSessionRevoker(r SessionRevoker) Option {
	return func(s *adminServiceImpl) {
		s.revoker = r
	}
}

// WithPendingRevocations 注入待补偿吊销仓储：提交后吊销成功时清除对应 outbox 行。
// 未注入时吊销成功后行会留给补偿器再处理一次（幂等，只是多一次 Redis 往返）。
func WithPendingRevocations(p repo.PendingRevocationRepo) Option {
	return func(s *adminServiceImpl) {
		s.pending = p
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

	// 变更、审计与吊销登记同事务（ADR 0003 / ADR 0006）：审计写失败即回滚，接口返回 500；
	// 吊销请求也必须先落库，否则「DB 已提交、进程崩溃」会让吊销彻底丢失。
	// before 来自事务内锁定读，不再有事务外预读被并发改走的窗口。
	var (
		change *repo.UserChange
		task   *repo.PendingRevocation
	)
	err = s.runUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo, pending repo.PendingRevocationRepo) error {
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
		// 边界必须在事务内取：它是「本次变更生效时刻」，既用于删除边界之前创建的会话，
		// 也用于 revoke:uid（毫秒边界，鉴权侧按会话创建时间判新旧）。
		// 取执行时刻会让重试误伤新登录。
		t, err := pending.Upsert(ctx, id, time.Now())
		if err != nil {
			return err
		}
		change, task = c, t
		return nil
	})
	if err != nil {
		return nil, s.mapTxError(ctx, "UpdateRole", err, targetUserID, actingUserID)
	}

	// 角色变更后立即吊销该用户所有旧 access token，使旧角色即时失效。
	// 与 SetStatus 禁用行为保持一致：权限变更必须立即生效，
	// 否则被降权用户的旧 token 在剩余 TTL 内仍携带旧 role。
	// 吊销在提交之后执行（不能放闭包内：MySQL 1213 重试会重复执行）；
	// 吊销失败时 outbox 行仍在，由补偿器重试，响应里也要说明未完成。
	revoked := s.revokeSessions(ctx, id, task)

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

	// 变更、审计与吊销登记同事务（ADR 0003 / ADR 0006），语义与 UpdateRole 一致。
	var (
		change *repo.UserChange
		task   *repo.PendingRevocation
	)
	err = s.runUserAuditTx(ctx, func(users repo.UserRepo, audit repo.AdminAuditRepo, pending repo.PendingRevocationRepo) error {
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
		// 只有「禁用」需要吊销（恢复 active 不吊销，也不登记补偿任务）。
		if status == repo.StatusDisabled {
			t, err := pending.Upsert(ctx, id, time.Now())
			if err != nil {
				return err
			}
			task = t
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
		revoked := s.revokeSessions(ctx, id, task)
		item.SessionsRevoked = &revoked
	}
	return &item, nil
}

// revokeSessions 在事务提交后立即尝试吊销，返回是否全部成功。
//
// task 是本次变更登记的任务快照：吊销使用任务自带的边界（只影响边界之前的凭证），
// 清理使用任务自带的 request_id（期间若又发生新变更，不能把新请求删掉）。
// 失败时不动 outbox 行，由补偿器按 interval 重试；成功时尽力删除，删除失败只会让
// 补偿器用同一边界幂等地多吊销一次，不会误伤新登录。
func (s *adminServiceImpl) revokeSessions(ctx context.Context, userID uuid.UUID, task *repo.PendingRevocation) bool {
	if s.revoker == nil {
		// 装配缺失不能让接口假装吊销成功：outbox 行仍在，补偿器（若已装配）会补做。
		s.LogInternal(ctx, "revoke sessions: session revoker 未装配，吊销交由补偿器",
			errors.New("SessionRevoker is nil"), baseservice.UserIDField(userID.String()))
		return false
	}
	if task == nil {
		// 登记缺失属于装载错误：没有边界就无法安全吊销，交给补偿器（若有行）处理。
		s.LogInternal(ctx, "revoke sessions: 缺少吊销任务快照",
			errors.New("pending revocation task is nil"), baseservice.UserIDField(userID.String()))
		return false
	}

	if err := s.revoker.RevokeUser(ctx, userID.String(), task.BoundaryAt); err != nil {
		s.LogInternal(ctx, "revoke sessions", err, baseservice.UserIDField(userID.String()))
		return false
	}

	if s.pending != nil {
		// 用任务身份（request_id）收尾：期间若又发生新变更，不能删掉新请求。
		if err := s.pending.Delete(ctx, userID, task.RequestID); err != nil {
			s.LogInternal(ctx, "clear pending revocation", err, baseservice.UserIDField(userID.String()))
		}
	}
	return true
}

// Authorize 以数据库为准解析用户当前角色（ADR 0006）。
//
// 为什么不能只看 JWT：降权/禁用是 DB 变更，旧 access token 里的 role 与 status 都会
// 停留在签发时刻。吊销失败或补偿尚未完成时，只信任 JWT 等于把旧权限原样放行。
// 敏感路由因此每次请求回查 DB，与 token 声明不一致即拒绝。
func (s *adminServiceImpl) Authorize(ctx context.Context, userID string) (string, error) {
	id, err := baseservice.ParseUUIDError(baseservice.CanonicalUserID(userID))
	if err != nil {
		return "", err
	}

	user, err := s.users.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			// 账号已不存在：令牌不再代表任何主体，按未认证处理。
			return "", domainerr.Wrap(domainerr.CodeUnauthenticated, "authorize: user not found", err)
		}
		s.LogInternal(ctx, "Authorize lookup", err, baseservice.UserIDField(userID))
		return "", domainerr.Wrap(domainerr.CodeInternal, "authorize: lookup user", err)
	}
	if user.Status != repo.StatusActive {
		return "", domainerr.New(domainerr.CodeAccountDisabled, "authorize: account disabled")
	}
	return user.Role, nil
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
func (s *adminServiceImpl) runUserAuditTx(ctx context.Context, fn func(repo.UserRepo, repo.AdminAuditRepo, repo.PendingRevocationRepo) error) error {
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
