# 多设备 / 单设备 Session 管理

通过配置 `auth.multi_device_enabled` 控制同一账号是否允许多设备同时在线。

## 配置

```yaml
auth:
  multi_device_enabled: true   # 默认：多设备
  # multi_device_enabled: false  # 单设备：新登录踢掉旧会话
```

环境变量：`AUTH_MULTI_DEVICE_ENABLED=true|false`

## 行为对比

| 场景 | 多设备（`true`） | 单设备（`false`） |
|------|------------------|-------------------|
| 用户 A 在手机登录 | 创建 session-1 | 创建 session-1 |
| 同一用户在电脑再登录 | 创建 session-2，两台都有效 | 创建 session-2，**session-1 立即失效** |
| 手机登出 | 仅吊销 session-1 | 吊销 session-1 |
| 改密 / 被禁用 | 吊销**全部** session + 用户级 access revoke | 同左 |

## 有效期语义（绝对过期）

Session 采用**绝对过期**，不是滑动过期：

- session 的 TTL 在登录时写入（`{prefix}:session:{sid}`），时长等于 `jwt.refresh_ttl`（默认 168h）；
- `Refresh` 只轮换 token，**不延长** session 的 TTL，也不重建 session；
- 因此用户最长在线时间 = 登录时刻 + `refresh_ttl`，到期后必须重新登录，即使手里还有一个“看起来很新”的 refresh token。

这样设计是为了避免 refresh token 变成“可无限续命的永久凭证”。如果将来需要滑动过期，必须同时续期
`session:{sid}` 与 `sessions:uid:{user_id}`，并更新本节与 [redis-keys.md](redis-keys.md) 第 7 节，不能只改一处。

`Auth` 中间件判断会话是否有效时**只看 `session:{sid}` 键**：键存在且 value 与当前 userID 一致即通过。
`sessions:uid` 集合只是 `RevokeAll` 的枚举索引，后续登录会顺带续期集合，但集合续期不会让已过期的旧 sid 复活。

## 刷新令牌轮换与重放检测（严格轮换）

refresh token 是**一次性凭证**：每次 `Refresh` 用 `SET NX` 原子地把它写进黑名单
（`{prefix}:blacklist:refresh:<sha256>`，TTL = 该票剩余寿命），同一张票第二次出现即视为重放。

重放的处置是**吊销整族会话**，而不只是拒绝本次刷新：

- `session:{sid}` 键被删除后，`Auth` 中间件的 `CheckAccess` 会立即拒绝该会话的 access token
  （不需要等 30 分钟自然过期）；
- 该会话此前轮换出的新 refresh token 也因会话失效而无法再刷新；
- 指标 `auth_refresh_replay_total{result}` 记录处置结果（`revoked` / `revoke_failed` / `no_session`），
  吊销失败会同时打 `LogInternal`，需要按日志人工排查（会话可能在 TTL 内继续有效）。

**代价**：并发重复刷新（同一 token 被两个请求同时使用，例如多标签页）会有一方被判为重放，
从而踢掉整个会话。这是严格轮换的预期行为——客户端应串行化刷新；如果将来要容忍这种并发，
应在重放分支加短 grace 窗口返回同一次签发结果，而不是放宽吊销语义。

## 技术实现

1. 每次登录生成 `session_id`（UUID），写入 JWT 的 `sid` 声明（access + refresh 均携带）。
2. Redis 记录会话状态，详见 [redis-keys.md](redis-keys.md) 第 7 节。
3. `Auth` 中间件校验：`sid` 在 Redis 中仍有效 **且** 未命中用户级 `revoke:uid`。
   两项检查合并为一次 MGET（`session.Store.CheckAccess`），每个已鉴权请求只需 1 次 Redis 往返。
4. Redis 故障时按 `auth.redis_fail_open` 策略降级（默认开发 `true`=放行，生产 `false`=拒绝）。
5. `Refresh` 保持同一 `sid` 轮换 token，不新建 session，也不续期 session（绝对过期，见上节）；
   同一 token 二次使用视为重放，吊销该 `sid` 会话并计入 `auth_refresh_replay_total`。
6. `Logout` 仅吊销当前 `sid` 对应 session（多设备下不影响其他设备）。

## 涉及文件

| 层级 | 路径 |
|------|------|
| 会话存储 | `internal/session/session.go` |
| JWT | `internal/auth/token.go`（`Claims.SessionID`） |
| 登录 | `internal/service/auth/login.go` |
| 刷新/登出 | `internal/service/auth/token.go` |
| 改密 | `internal/service/user/service.go` |
| 重置密码 | `internal/service/auth/reset.go` |
| 禁用用户 | `internal/service/admin/service.go` |
| 中间件 | `internal/http/middleware/auth.go` |
| 装配 | `internal/app/app.go` |

## 本地验证

```bash
# 单设备模式（docker-compose 或 local.yaml）
AUTH_MULTI_DEVICE_ENABLED=false

# 1. 用户登录拿 token-A
# 2. 同一账号再次登录拿 token-B
# 3. 用 token-A 调 /api/v1/user/profile → 401
# 4. 用 token-B 调 /api/v1/user/profile → 200
```
