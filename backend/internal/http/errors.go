package http

import (
	"net/http"

	"backend/internal/service/domainerr"
	"backend/pkg/errcode"
	"backend/pkg/resp"

	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// domainErrcode 把 service 层领域错误映射为对外业务错误。
//
// 未识别的错误（非 domainerr，或新增 Code 漏配）一律 500：不泄漏内部细节，
// 并让漏配通过 errors_test.go 显性失败。
func domainErrcode(err error) *errcode.Error {
	code, ok := domainerr.CodeOf(err)
	if !ok {
		return errcode.ErrInternal
	}

	switch code {
	case domainerr.CodeInvalidArgument:
		return errcode.ErrBadRequest
	case domainerr.CodeValidation:
		return errcode.ErrValidation
	case domainerr.CodeUnauthenticated:
		return errcode.ErrUnauthorized
	case domainerr.CodeInvalidCredentials:
		return errcode.ErrInvalidCredentials
	case domainerr.CodeWrongPassword:
		return errcode.ErrWrongPassword
	case domainerr.CodeSamePassword:
		return errcode.ErrSamePassword
	case domainerr.CodeCannotModifySelf:
		return errcode.ErrCannotModifySelf
	case domainerr.CodeAccountLocked:
		return errcode.ErrAccountLocked
	case domainerr.CodeAccountDisabled:
		return errcode.ErrAccountDisabled
	case domainerr.CodeInvalidCode:
		return errcode.ErrInvalidCode
	case domainerr.CodeUnsupportedGrant:
		return errcode.ErrUnsupportedGrant
	case domainerr.CodeInvalidToken:
		return errcode.ErrInvalidToken
	case domainerr.CodeLoginUserNotFound:
		return errLoginUserNotFound
	case domainerr.CodeChannelUnavailable:
		return errChannelUnavailable
	case domainerr.CodeForbidden:
		return errcode.ErrForbidden
	case domainerr.CodeNotFound:
		return errcode.ErrNotFound
	case domainerr.CodeAlreadyExists:
		return errcode.ErrAlreadyExists
	case domainerr.CodeLastAdmin:
		return errcode.ErrLastAdmin
	case domainerr.CodeTooManyRequests:
		return errcode.ErrTooManyRequests
	case domainerr.CodeUnavailable:
		return errcode.ErrServiceUnavailable
	default:
		return errcode.ErrInternal
	}
}

// 两个历史文案变体（同一业务码、不同 msgID）以适配层包级值返回：
// WithMessage 是 errcode 的既有机制，不把它们扩进 pkg/errcode 的公共词汇表。
var (
	errLoginUserNotFound  = errcode.ErrNotFound.WithMessage("err_user_not_found")
	errChannelUnavailable = errcode.ErrBadRequest.WithMessage("err_code_channel_unavailable")
)

const contextKeyLogger = "http:logger"

// injectRequestLogger 把路由层选定的 *zap.Logger 注入 Gin Context，
// 供 failDomain 等包内错误出口复用，彻底消除对全局 zap.L() 的依赖。
func injectRequestLogger(logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(contextKeyLogger, logger)
		c.Next()
	}
}

func requestLogger(c *gin.Context) *zap.Logger {
	if c != nil {
		if raw, ok := c.Get(contextKeyLogger); ok {
			if l, ok := raw.(*zap.Logger); ok && l != nil {
				return l
			}
		}
	}
	return zap.NewNop()
}

// failDomain 是已迁移模块的统一错误出口。
// resp.Fail 仍负责请求超时改写 503 与 i18n 翻译。
//
// 5xx 额外记一条带 request_id 的错误日志：domainerr 的 Msg/cause 只用于日志，
// 不写进响应；若这里不落日志，未映射的 Code 或非 service 来源的内部错误会只剩一个 500。
func failDomain(c *gin.Context, err error) {
	e := domainErrcode(err)
	if e.HTTPStatus >= http.StatusInternalServerError {
		fields := make([]zap.Field, 0, 5)
		if c.Request != nil {
			fields = append(fields,
				zap.String("request_id", requestid.Get(c)),
				zap.String("method", c.Request.Method),
				zap.String("path", c.FullPath()),
			)
		}
		fields = append(fields, zap.Int("biz_code", e.Code), zap.Error(err))
		requestLogger(c).Error("请求以 5xx 结束：domainerr 未映射或内部错误", fields...)
	}
	resp.Fail(c, e)
}
