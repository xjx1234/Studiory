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
| 改密 / 重置密码 / 被禁用 | 事务内登记任务，提交后按固定边界吊销旧 session + 用户级 access revoke；失败持久化补偿 | 同左 |

## 并发保证（两种模式）

单设备模式的「新登录踢掉旧会话」由**一次 Redis Lua 原子操作**完成（删旧会话 → 写新会话 → 切活动指针），
而不是三条独立命令。原因是后者存在可交错窗口：两个并发登录各自 `RevokeAll`（此时都还没有旧会话）、
各自写自己的 `session:{sid}`、再各自写指针，最终两个 session 键都会留下，且都通过校验。

除原子写之外，单设备模式的 `Validate` / `CheckAccess` 还要求
`active_session:uid:{user_id}` **指向当前 sid**——活动指针是「同一时刻最多一个有效会话」的最终裁决者。
两层保证的效果是：即使仍有历史残留的 session 键（并发交错、旧版本遗留），它也不会被放行。

多设备模式的问题在**索引漂移**：注册原来是「写 `session:{sid}` → `SADD` 索引」两条命令，
`RevokeAll` 是「`SMEMBERS` → 逐个删会话键 → 删索引」三条命令。若登录正好落在 `SMEMBERS` 之后、
删索引之前，索引被整把删掉而新会话键还在——该会话**有效但不在索引里**，之后任何 `RevokeAll`
（改密、禁用账号）都看不到它，而 `RevokeAll` 仍返回成功。索引是唯一枚举来源，漂移后没有兜底，
所以注册/登出/全量吊销全部收敛为单条 Lua 脚本。

> 这类缺陷 `go test -race` 抓不到：问题不在共享内存竞态，而在 Redis 多条命令之间的窗口。
> 回归用例见 `internal/session/session_test.go`：
> `TestStore_SingleDevice_InterleavedRegisterLeavesOneValidSession`、
> `TestStore_SingleDevice_ConcurrentRegisterKeepsSingleSession`、
> `TestStore_MultiDevice_RegisterDuringRevokeAllStaysRevocable`（用阻塞 hook 固定交错时序，改回多步实现即转红）。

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

**唯一性前提**：每次签发都写入随机 `jti`（`Claims.ID`）。同用户、同角色、同会话的 payload
其余字段只有 `sub/aud/iat/exp`，而 `jwt.NumericDate` 默认按秒截断、HS256 又是确定性签名——
缺少 `jti` 时同一秒内签出的两张票逐字节相同，`Refresh` 返回的“新票”就是刚被写进黑名单的那张，
客户端下一次刷新必被判重放并吊销会话。改动签发逻辑时不要移除 `jti`，
回归用例见 `internal/auth/token_test.go` 的 `TestIssueTokenPair_SameSecondTokensAreUnique`。

## 技术实现

1. 每次登录生成 `session_id`（UUID），写入 JWT 的 `sid` 声明（access + refresh 均携带）。
2. Redis 记录会话状态，详见 [redis-keys.md](redis-keys.md) 第 7 节。单设备模式的注册/登出/全量吊销
   均为单条 Lua 原子脚本，避免多命令交错留下多个有效会话。
3. `Auth` 中间件校验：`sid` 在 Redis 中仍有效 **且** 未命中用户级 `revoke:uid`。
   两项检查合并为一次 MGET（`session.Store.CheckAccess`），每个已鉴权请求只需 1 次 Redis 往返。
4. Redis 故障时按 `auth.redis_fail_open` 策略降级（默认开发 `true`=放行，生产 `false`=拒绝）。
5. `Refresh` 保持同一 `sid` 轮换 token，不新建 session，也不续期 session（绝对过期，见上节）；
   同一 token 二次使用视为重放，吊销该 `sid` 会话并计入 `auth_refresh_replay_total`。
6. `Logout` 仅吊销当前 `sid` 对应 session（多设备下不影响其他设备）。
7. 后台改角色/禁用的全端吊销是两段式（ADR 0006）：管理事务内 upsert
   `pending_session_revocations`（同一用户一行，`version` 每次 +1，`boundary_at` 记录本次
   失效边界），提交后立即用**本次任务的版本与边界**吊销并删除该行；失败时行保留，
   由 `internal/revocation.Compensator`（启动即跑一次，之后每 30s）重试，进程重启不丢。
   补偿完成前，`/admin` 路由由 `RequireRoleDB` 回查 DB 角色，旧令牌拿不到管理权限。
8. 吊销带固定边界，因此**可重复执行**：会话值里存了创建时间（`uid|createdUnixMs`），
   `RevokeAllBefore` 只删边界之前创建的会话；`revoke:uid` 写入的是同一个边界
   （Unix 毫秒，取大值不回退），鉴权侧按「会话创建时间 <= 边界」判定，**不看 token 的
   秒级 iat**——否则边界同一秒内新登录的票会「Validate 通过、鉴权被拒」。
   重试、多副本重复执行都不会踢掉权限变更之后重新登录的会话。
9. 失败任务按 `30s × attempts`（封顶 10 分钟）退避，调度只取到期任务，
   避免最早的一批失败任务长期占满批次、让后面的健康任务排不上。
10. 每轮补偿有独立超时（默认 30s），避免 Redis 半死不活时一轮无限期挂住；
    停机时 `App.Close` 先取消循环、再等待在途轮次退出（5s 兜底）才关闭 DB/Redis，
    因此不会出现「关库瞬间补偿器仍在写」的 `is closed` 报错。
    `session_revocation_pending` 表示包含退避的总积压，`session_revocation_due` 表示到期数，
    `session_revocation_batch_size` 表示本实例本批提取量。先核对采样时间，不要将副本积压相加。处置结果和采样口径见[指标说明](metrics.md#会话吊销补偿revocation)。

**观测补偿积压**：

```sql
SELECT user_id, request_id, version, boundary_at, requested_at, attempts,
       last_attempt_at, next_attempt_at, last_error
  FROM pending_session_revocations
 ORDER BY next_attempt_at;
```

任务身份是 `request_id`（每次登记换新；`version` 只用于排障）。

日志关键字：单条失败 `session revocation retry failed`（带 `user_id`/`version`/`boundary`/`attempts`），
整轮仍有积压 `some revocations still pending`，恢复收尾 `pending revocations completed`。
有积压说明 Redis 侧写入持续失败，需先恢复 Redis；行不会自动过期。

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
| 吊销与补偿 | `internal/revocation/revoker.go`、`internal/revocation/compensator.go` |
| 补偿表 | `backend/migrations/000009_pending_session_revocations.up.sql`、`backend/migrations/mysql/000006_pending_session_revocations.up.sql` |
| 中间件 | `internal/http/middleware/auth.go`（`Auth` / `RequireRoleDB`） |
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
