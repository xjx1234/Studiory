package authservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
//   - 密码落库后吊销全部 session 并写 uid 级吊销时间戳，旧 access/refresh 立即失效
//     （与 user.ChangePassword 同口径）。
//
// 吊销失败不回滚密码（已经落库），但会打内部日志：否则用户以为所有设备都已踢下线，
// 实际旧 token 还能用到自然过期。
func (s *AuthServiceImpl) ResetPassword(ctx context.Context, in *ResetPasswordInput) error {
	phone := strings.TrimSpace(in.Phone)
	email := strings.TrimSpace(in.Email)
	switch {
	case phone == "" && email == "":
		return domainerr.New(domainerr.CodeInvalidArgument, "phone or email is required")
	case phone != "" && email != "":
		return domainerr.New(domainerr.CodeInvalidArgument, "reset accepts either phone or email")
	}
	if strings.TrimSpace(in.NewPassword) == "" {
		return domainerr.New(domainerr.CodeInvalidArgument, "new password is required")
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
		return domainerr.New(domainerr.CodeAccountLocked, "account temporarily locked")
	}

	valid, err := s.verifyCode(ctx, codeType, target, strings.TrimSpace(in.Code))
	if err != nil {
		return err
	}
	if !valid {
		s.recordLoginFail(ctx, account)
		return domainerr.New(domainerr.CodeInvalidCode, "verification code mismatch")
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
			return domainerr.Wrap(domainerr.CodeLoginUserNotFound, "reset user not found", e)
		}
		s.LogInternal(ctx, "ResetPassword lookup user", e, baseservice.TargetField(target))
		return domainerr.Wrap(domainerr.CodeInternal, "reset password: lookup user", e)
	}

	hash, hErr := bcrypt.GenerateFromPassword([]byte(in.NewPassword), bcryptCost)
	if hErr != nil {
		s.LogInternal(ctx, "ResetPassword hash password", hErr, baseservice.UserIDField(user.ID.String()))
		return domainerr.Wrap(domainerr.CodeInternal, "reset password: hash", hErr)
	}
	if _, uErr := s.users.UpdatePassword(ctx, user.ID, string(hash)); uErr != nil {
		s.LogInternal(ctx, "ResetPassword update password", uErr, baseservice.UserIDField(user.ID.String()))
		return domainerr.Wrap(domainerr.CodeInternal, "reset password: update password", uErr)
	}

	s.clearLoginFail(ctx, account)
	s.revokeAllSessions(ctx, user.ID.String())
	return nil
}

// revokeAllSessions 吊销用户全部会话，并写入 uid 级吊销时间戳。
// 键名必须用 canonical UUID（id.String()）：JWT claim、路径参数与库内 ID 形式不一致时，
// 写出的键没人读，旧 access token 会继续存活到自然过期。
func (s *AuthServiceImpl) revokeAllSessions(ctx context.Context, userID string) {
	if userID == "" {
		return
	}
	if s.sessions != nil {
		if err := s.sessions.RevokeAll(ctx, userID); err != nil {
			s.LogInternal(ctx, "ResetPassword revoke sessions", err, baseservice.UserIDField(userID))
		}
	}
	if s.cache != nil && s.tokens != nil {
		key := fmt.Sprintf("%s:revoke:uid:%s", s.codePrefix, userID)
		value := fmt.Sprintf("%d", time.Now().Unix())
		if err := s.cache.Set(ctx, key, value, s.tokens.AccessTokenTTL()); err != nil {
			s.LogInternal(ctx, "ResetPassword revoke access tokens", err, baseservice.UserIDField(userID))
		}
	}
}
