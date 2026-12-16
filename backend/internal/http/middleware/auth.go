package middleware

import (
	"context"
	"strings"
	"time"

	"backend/internal/auth"
	"backend/internal/service/domainerr"
	"backend/internal/session"
	"backend/pkg/errcode"
	"backend/pkg/resp"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const ContextKeyUserID = "userID"
const ContextKeyUserRole = "userRole"

// Auth 验证请求头中的 JWT Access Token，将用户信息注入 Gin Context。
// 验证失败时直接返回 401，不继续执行后续 Handler。
//
// 吊销检查与 session 校验合并为一次 Redis MGET（session.Store.CheckAccess），
// 每个已鉴权请求只需一次往返。sessions 为 nil 时跳过这两项检查（仅用于单测）。
// failOpen 控制 Redis 故障时的降级策略：true=放行（可用性优先）；false=拒绝（安全性优先）。
func Auth(issuer *auth.TokenIssuer, sessions *session.Store, failOpen bool, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw := c.GetHeader("Authorization")
		if raw == "" {
			resp.Fail(c, errcode.ErrUnauthorized)
			return
		}

		parts := strings.SplitN(raw, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			resp.Fail(c, errcode.ErrInvalidToken)
			return
		}

		claims, err := issuer.ParseAccessToken(parts[1])
		if err != nil {
			resp.Fail(c, errcode.ErrInvalidToken)
			return
		}

		if sessions != nil {
			var issuedAt *time.Time
			if claims.IssuedAt != nil {
				iat := claims.IssuedAt.Time
				issuedAt = &iat
			}
			valid, stateErr := sessions.CheckAccess(c.Request.Context(), claims.UserID, claims.SessionID, issuedAt)
			if stateErr != nil {
				strategy := "fail-open"
				if !failOpen {
					strategy = "fail-closed"
				}
				if logger != nil {
					logger.Warn("access token state check unavailable, "+strategy,
						zap.Error(stateErr),
						zap.String("user_id", claims.UserID),
					)
				}
				if !failOpen {
					resp.Fail(c, errcode.ErrInvalidToken)
					return
				}
			} else if !valid {
				resp.Fail(c, errcode.ErrInvalidToken)
				return
			}
		}

		c.Set(ContextKeyUserID, claims.UserID)
		c.Set(ContextKeyUserRole, claims.Role)
		c.Next()
	}
}

// RoleLookup 以数据库为准解析用户当前角色；账号不存在或已禁用返回错误。
// 由管理服务实现（adminservice.Service.Authorize），中间件不直接依赖仓储层。
type RoleLookup func(ctx context.Context, userID string) (string, error)

// RequireRoleDB 要求当前用户具备指定角色之一，且角色以数据库为准。
//
// 与 RequireRole 的区别：敏感路由不能只信任 JWT 里的 role claim。降权/禁用是 DB 变更，
// 旧 access token 里的声明会停留在签发时刻；吊销失败或补偿未完成时（ADR 0006），
// 只校验 claim 等于把旧权限原样放行。这里每次请求回查 DB：
//   - 账号不存在 / 已禁用 → 401 / 403；
//   - DB 角色与 token 声明不一致（已被降权或提权）→ 403，要求重新登录换票；
//   - DB 查询失败 → 500，宁可拒绝也不放行。
//
// 必须挂在 Auth() 之后（依赖 ContextKeyUserID）。
func RequireRoleDB(lookup RoleLookup, roles ...string) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		allowed[role] = struct{}{}
	}

	return func(c *gin.Context) {
		if lookup == nil {
			// 装配错误必须响亮失败，不能静默退化成「只看 JWT」。
			resp.Fail(c, errcode.ErrInternal)
			return
		}

		rawUserID, exists := c.Get(ContextKeyUserID)
		if !exists {
			resp.Fail(c, errcode.ErrUnauthorized)
			return
		}
		uid, ok := rawUserID.(string)
		if !ok || uid == "" {
			resp.Fail(c, errcode.ErrUnauthorized)
			return
		}

		role, err := lookup(c.Request.Context(), uid)
		if err != nil {
			resp.Fail(c, roleLookupErrcode(err))
			return
		}

		if rawClaim, ok := c.Get(ContextKeyUserRole); ok {
			if claim, ok := rawClaim.(string); ok && claim != role {
				resp.Fail(c, errcode.ErrForbidden)
				return
			}
		}
		if _, ok := allowed[role]; !ok {
			resp.Fail(c, errcode.ErrForbidden)
			return
		}

		// 用 DB 角色覆盖上下文：后续 handler 与审计只能看到权威值。
		c.Set(ContextKeyUserRole, role)
		c.Next()
	}
}

// roleLookupErrcode 把 Authorize 返回的领域错误映射为对外错误。
//
// 中间件是 http 的子包，不能反向 import 父包（failDomain 在那里），
// 因此这里只维护敏感路由需要的最小映射；未识别的错误一律 500（拒绝且留痕）。
func roleLookupErrcode(err error) *errcode.Error {
	code, _ := domainerr.CodeOf(err)
	switch code {
	case domainerr.CodeUnauthenticated, domainerr.CodeInvalidArgument, domainerr.CodeInvalidToken:
		return errcode.ErrUnauthorized
	case domainerr.CodeAccountDisabled:
		return errcode.ErrAccountDisabled
	case domainerr.CodeForbidden:
		return errcode.ErrForbidden
	case domainerr.CodeUnavailable:
		return errcode.ErrServiceUnavailable
	default:
		return errcode.ErrInternal
	}
}

// RequireRole 要求当前用户具备指定角色之一（只信任 JWT 里的 role claim）。
// 必须挂在 Auth() 之后，否则上下文中不会存在 userRole。
//
// 只适用于「权限变更即时性不敏感」的路由。凡是降权/禁用后必须立刻失效的敏感路由
// （如 /admin），必须用 RequireRoleDB 以数据库角色为准——claim 会停留在签发时刻，
// 吊销失败或补偿未完成时旧令牌仍带着旧角色（ADR 0006）。
func RequireRole(roles ...string) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		allowed[role] = struct{}{}
	}

	return func(c *gin.Context) {
		rawRole, exists := c.Get(ContextKeyUserRole)
		if !exists {
			resp.Fail(c, errcode.ErrUnauthorized)
			return
		}

		role, ok := rawRole.(string)
		if !ok {
			resp.Fail(c, errcode.ErrForbidden)
			return
		}
		if _, ok := allowed[role]; !ok {
			resp.Fail(c, errcode.ErrForbidden)
			return
		}

		c.Next()
	}
}
