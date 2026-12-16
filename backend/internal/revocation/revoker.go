// Package revocation 负责权限变更（改角色 / 禁用账号 / 改密）后的会话吊销：
// 管理事务提交后立即尝试吊销，失败时由补偿器按 outbox 表持久化重试。
//
// 为什么需要补偿：吊销写在 Redis，业务变更写在 DB，两者无法同事务。只做「提交后
// 尝试一次、失败记日志」，在 Redis 故障或进程重启时会让被降权用户的旧 access token
// 一直可用到自然过期（默认 30 分钟）。outbox 把吊销请求与业务变更放进同一个 DB
// 事务，Redis 故障恢复后补偿器仍能把它做完。
//
// 为什么吊销要带「固定边界」：补偿至少执行一次，可能重试、也可能被多副本重复执行。
// 无条件 RevokeAll 会把重试期间用户重新登录产生的合法会话一起踢掉，所以每个任务
// 携带登记时刻作为失效边界，只吊销边界之前创建的会话与签发的 token（ADR 0006 修订）。
//
// 注意：补偿只解决「最终会吊销」。在补偿完成前必须让旧令牌拿不到敏感权限，
// 这一半由鉴权侧以 DB 角色为准（middleware.RequireRoleDB + admin.Authorize）保证。
package revocation

import (
	"context"
	"errors"
	"fmt"
	"time"

	baseservice "backend/internal/service"
	"backend/internal/session"

	"github.com/redis/go-redis/v9"
)

// setRevokeBoundaryLua 只在「新边界更晚」时写入 revoke:uid。
//
// 为什么不能直接 SET：不同任务（旧版本落后于新版本）可能乱序到达；用较旧的时间戳
// 覆盖较新的值，会让已经失效的 token 重新通过 iat 比较（iat > 旧边界）。
// 取大值保证边界单调推进，重试与乱序都安全。
// KEYS: 1=revokeKey  ARGV: 1=边界(Unix 秒) 2=TTL(ms)
const setRevokeBoundaryLua = `
local cur = redis.call('GET', KEYS[1])
if (not cur) or (tonumber(cur) or 0) < tonumber(ARGV[1]) then
    redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
end
return 1
`

// Revoker 按固定边界吊销用户的会话与已签发 access token。
type Revoker struct {
	sessions  *session.Store
	rdb       redis.UniversalClient
	keyPrefix string
	accessTTL time.Duration
}

// NewRevoker 构造吊销组件。sessions/rdb 允许为 nil（单测只覆盖其中一条路径），
// 生产由 app 装配两者。
func NewRevoker(sessions *session.Store, rdb redis.UniversalClient, keyPrefix string, accessTTL time.Duration) *Revoker {
	return &Revoker{sessions: sessions, rdb: rdb, keyPrefix: keyPrefix, accessTTL: accessTTL}
}

// RevokeUser 吊销用户在 boundary（含）之前创建的会话，并把 access token 的失效边界
// 推进到 boundary：边界之前签发的 token 会被中间件拒绝，之后签发的（重新登录）不受影响。
//
// 两个动作都会尝试，错误合并返回：任一步失败都意味着旧令牌在 TTL 内可能仍然有效，
// 调用方必须按「吊销未完成」处理（保留 outbox 行、响应里标记 sessions_revoked=false）。
// 操作幂等：同一 boundary 重复执行结果相同，不会误伤新会话。
func (r *Revoker) RevokeUser(ctx context.Context, userID string, boundary time.Time) error {
	// 吊销键必须和中间件读取的那把完全一致：路径参数允许大写/`{}`/`urn:uuid:` 形式，
	// 而读取方用的是 JWT 里的 canonical uid。不归一化等于写了一把没人读的键——
	// 接口返回成功，旧 token 却在剩余 TTL 内继续可用。
	canonical := baseservice.CanonicalUserID(userID)

	var errs []error
	if r.sessions != nil {
		if err := r.sessions.RevokeAllBefore(ctx, canonical, boundary); err != nil {
			errs = append(errs, fmt.Errorf("revoke sessions: %w", err))
		}
	}
	if r.rdb != nil && r.accessTTL > 0 {
		// 边界用毫秒：会话创建时间也是毫秒，CheckAccess 优先按「会话创建时间 <= 边界」
		// 判新旧。秒级截断会把同一秒内变更之后的新登录一起拒掉（Validate 通过但
		// CheckAccess 拒绝），而补偿重试始终使用同一个边界，不会随执行时刻漂移。
		key := fmt.Sprintf("%s:revoke:uid:%s", r.keyPrefix, canonical)
		err := r.rdb.Eval(ctx, setRevokeBoundaryLua, []string{key},
			boundary.UnixMilli(), r.accessTTL.Milliseconds(),
		).Err()
		if err != nil {
			errs = append(errs, fmt.Errorf("set revoke boundary: %w", err))
		}
	}
	return errors.Join(errs...)
}
