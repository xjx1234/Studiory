package authservice

import (
	"context"
	"errors"
	"strings"

	"backend/internal/repo"
	baseservice "backend/internal/service"
	"backend/internal/service/domainerr"

	"golang.org/x/crypto/bcrypt"
)

// ResetPasswordInput 是「验证码重置密码」请求。Phone/Email 二选一。
type ResetPasswordInput struct {
	Phone       string
	Email       string
	Code        string
	NewPassword string
}

// ResetPassword 通过一次性验证码重设密码，并在成功后吊销该用户全部会话。
//
// 安全约束：
//   - 复用登录的账号级锁定（5 次/10 分钟），防止分布式爆破验证码；
//   - 验证码本身还有单码尝试上限（默认 3 次，见 verifyCodeLua），失败到上限即作废；
//   - 验证码在验码成功时即被消费；后续步骤失败需要重新获取验证码；
//   - 密码与吊销任务同事务落库；失败回滚密码，验证码已消费需重新获取；
//   - 提交后立即吊销，失败返回 false,nil，由后台补偿，不能重复提交改密请求。
func (s *AuthServiceImpl) ResetPassword(ctx context.Context, in *ResetPasswordInput) (bool, error) {
	if in == nil {
		return false, domainerr.New(domainerr.CodeInvalidArgument, "nil reset input")
	}
	phone := strings.TrimSpace(in.Phone)
	email := strings.TrimSpace(in.Email)
	switch {
	case phone == "" && email == "":
		return false, domainerr.New(domainerr.CodeInvalidArgument, "phone or email is required")
	case phone != "" && email != "":
		return false, domainerr.New(domainerr.CodeInvalidArgument, "reset accepts either phone or email")
	}
	if strings.TrimSpace(in.NewPassword) == "" {
		return false, domainerr.New(domainerr.CodeInvalidArgument, "new password is required")
	}

	codeType, target := "sms", phone
	if email != "" {
		codeType, target = "email", email
	}
	target = canonicalTarget(codeType, target)
	account := loginAccountID(
		condStr(codeType == "sms", target, ""),
		condStr(codeType == "email", target, ""),
		"",
	)

	if s.isLoginLocked(ctx, account) {
		return false, domainerr.New(domainerr.CodeAccountLocked, "account temporarily locked")
	}

	valid, err := s.verifyCode(ctx, codeType, target, strings.TrimSpace(in.Code))
	if err != nil {
		return false, err
	}
	if !valid {
		s.recordLoginFail(ctx, account)
		return false, domainerr.New(domainerr.CodeInvalidCode, "verification code mismatch")
	}

	var (
		user *repo.User
		e    error
	)
	if codeType == "sms" {
		user, e = s.users.GetByPhone(ctx, target)
	} else {
		user, e = s.users.GetByEmail(ctx, target)
	}
	if e != nil {
		if errors.Is(e, repo.ErrNotFound) {
			// 验证码已证明渠道归属，此时返回 404 不会扩大枚举面（仍需先收到码）。
			return false, domainerr.Wrap(domainerr.CodeLoginUserNotFound, "reset user not found", e)
		}
		s.LogInternal(ctx, "ResetPassword lookup user", e, baseservice.TargetField(target))
		return false, domainerr.Wrap(domainerr.CodeInternal, "reset password: lookup user", e)
	}

	hash, hErr := bcrypt.GenerateFromPassword([]byte(in.NewPassword), bcryptCost)
	if hErr != nil {
		s.LogInternal(ctx, "ResetPassword hash password", hErr, baseservice.UserIDField(user.ID.String()))
		return false, domainerr.Wrap(domainerr.CodeInternal, "reset password: hash", hErr)
	}
	if s.passwords == nil {
		return false, domainerr.New(domainerr.CodeInternal, "password updater is not configured")
	}
	revoked, err := s.passwords.UpdatePassword(ctx, user.ID, string(hash))
	if err != nil {
		s.LogInternal(ctx, "ResetPassword transaction", err, baseservice.UserIDField(user.ID.String()))
		return false, domainerr.Wrap(domainerr.CodeInternal, "reset password transaction", err)
	}
	s.clearLoginFail(ctx, account)
	return revoked, nil
}
