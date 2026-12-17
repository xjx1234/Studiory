package userservice

import (
	"context"
	"errors"

	"backend/internal/auth"
	"backend/internal/repo"
	"backend/internal/revocation"
	baseservice "backend/internal/service"
	"backend/internal/service/domainerr"
	pkgvalidator "backend/pkg/validator"

	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

// ProfileResult 用户资料（对外输出结构）。
type ProfileResult struct {
	ID       string `json:"id"`
	Phone    string `json:"phone,omitempty"`
	Email    string `json:"email,omitempty"`
	Nickname string `json:"nickname"`
	Avatar   string `json:"avatar"`
	Role     string `json:"role"`
}

// UpdateProfileInput 更新资料请求（PATCH 语义）：nil 表示未提供、保持原值；
// 显式传入的空串用于清空该字段。
type UpdateProfileInput struct {
	Nickname *string
	Avatar   *string
}

// ChangePasswordInput 改密请求。
type ChangePasswordInput struct {
	OldPassword string
	NewPassword string
}

// Service 定义用户模块业务入口（profile 相关）。
//
// 错误一律返回 domainerr（Code + cause），不感知 HTTP 状态码与 i18n；
// 映射集中在 internal/http/errors.go（ADR 0004）。
type Service interface {
	GetProfile(ctx context.Context, userID string) (*ProfileResult, error)
	UpdateProfile(ctx context.Context, userID string, in *UpdateProfileInput) (*ProfileResult, error)
	// ChangePassword 修改密码。返回的 bool 表示「旧会话与 access token 是否已成功吊销」：
	// false,nil 表示密码与吊销任务已提交，后台将自动补偿，无需重复改密。
	ChangePassword(ctx context.Context, userID string, in *ChangePasswordInput) (bool, error)
}

type userServiceImpl struct {
	baseservice.LogSupport

	users     repo.UserRepo
	passwords revocation.PasswordUpdater
}

type Option func(*userServiceImpl)

// New 创建 UserService。
func New(users repo.UserRepo, opts ...Option) Service {
	s := &userServiceImpl{users: users}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func WithLogger(logger *zap.Logger) Option {
	return func(s *userServiceImpl) {
		s.SetLogger(logger)
	}
}

// WithPasswordUpdater 注入同事务改密及持久化吊销组件，写操作必需。
func WithPasswordUpdater(w revocation.PasswordUpdater) Option {
	return func(s *userServiceImpl) { s.passwords = w }
}

func (s *userServiceImpl) GetProfile(ctx context.Context, userID string) (*ProfileResult, error) {
	id, err := baseservice.ParseUUIDError(userID)
	if err != nil {
		return nil, err
	}

	user, err := s.users.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, domainerr.Wrap(domainerr.CodeNotFound, "user not found", err)
		}
		s.LogInternal(ctx, "GetProfile lookup user", err, baseservice.UserIDField(userID))
		return nil, domainerr.Wrap(domainerr.CodeInternal, "get profile", err)
	}

	return toProfileResult(user), nil
}

func (s *userServiceImpl) UpdateProfile(ctx context.Context, userID string, in *UpdateProfileInput) (*ProfileResult, error) {
	id, err := baseservice.ParseUUIDError(userID)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, domainerr.New(domainerr.CodeInvalidArgument, "nil profile input")
	}
	if in.Avatar != nil && !pkgvalidator.IsValidAvatarURL(*in.Avatar) {
		return nil, domainerr.New(domainerr.CodeValidation, "invalid avatar url")
	}

	user, err := s.users.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, domainerr.Wrap(domainerr.CodeNotFound, "user not found", err)
		}
		s.LogInternal(ctx, "UpdateProfile lookup user", err, baseservice.UserIDField(userID))
		return nil, domainerr.Wrap(domainerr.CodeInternal, "update profile: lookup user", err)
	}

	nickname := user.Nickname
	if in.Nickname != nil {
		nickname = *in.Nickname
	}
	avatar := user.Avatar
	if in.Avatar != nil {
		avatar = *in.Avatar
	}

	updated, err := s.users.UpdateProfile(ctx, id, nickname, avatar)
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, domainerr.Wrap(domainerr.CodeNotFound, "user not found", err)
		}
		s.LogInternal(ctx, "UpdateProfile update user", err, baseservice.UserIDField(userID))
		return nil, domainerr.Wrap(domainerr.CodeInternal, "update profile: update user", err)
	}
	return toProfileResult(updated), nil
}

func (s *userServiceImpl) ChangePassword(ctx context.Context, userID string, in *ChangePasswordInput) (bool, error) {
	if in == nil || in.OldPassword == "" || in.NewPassword == "" {
		return false, domainerr.New(domainerr.CodeInvalidArgument, "old and new password are required")
	}

	id, err := baseservice.ParseUUIDError(userID)
	if err != nil {
		return false, err
	}

	user, err := s.users.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return false, domainerr.Wrap(domainerr.CodeNotFound, "user not found", err)
		}
		s.LogInternal(ctx, "ChangePassword lookup user", err, baseservice.UserIDField(userID))
		return false, domainerr.Wrap(domainerr.CodeInternal, "change password: lookup user", err)
	}

	if user.PasswordHash == nil || *user.PasswordHash == "" {
		return false, domainerr.New(domainerr.CodeInvalidCredentials, "password login not available: no password set")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(in.OldPassword)); err != nil {
		return false, domainerr.Wrap(domainerr.CodeWrongPassword, "old password mismatch", err)
	}

	if in.NewPassword == in.OldPassword {
		return false, domainerr.New(domainerr.CodeSamePassword, "new password equals old password")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(in.NewPassword), auth.PasswordHashCost)
	if err != nil {
		s.LogInternal(ctx, "ChangePassword hash new password", err, baseservice.UserIDField(userID))
		return false, domainerr.Wrap(domainerr.CodeInternal, "change password: hash new password", err)
	}

	if s.passwords == nil {
		return false, domainerr.New(domainerr.CodeInternal, "password updater is not configured")
	}
	revoked, err := s.passwords.UpdatePassword(ctx, id, string(hash))
	if err != nil {
		s.LogInternal(ctx, "ChangePassword transaction", err, baseservice.UserIDField(userID))
		return false, domainerr.Wrap(domainerr.CodeInternal, "change password transaction", err)
	}
	return revoked, nil
}

func toProfileResult(u *repo.User) *ProfileResult {
	r := &ProfileResult{
		ID:       u.ID.String(),
		Nickname: u.Nickname,
		Avatar:   u.Avatar,
		Role:     u.Role,
	}
	if u.Phone != nil {
		r.Phone = *u.Phone
	}
	if u.Email != nil {
		r.Email = *u.Email
	}
	return r
}
