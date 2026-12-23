# ADR 0006: 权限变更的会话吊销补偿（outbox）与敏感路由以 DB 角色为准

- 状态：Accepted（2026-12-16，同日修订）
- 日期：2026-12-16
- 修订：2026-12-17，NEXT-01 将改密和验证码重置密码纳入同一 outbox。
- 修订：2026-12-22，补偿器增加单轮超时（默认 30s）与停机等待：`Run` 退出时关闭 `Done()`，
  `App.Close` 先等待在途轮次（5s 兜底）再关闭 DB/Redis；新增 `Observer` 输出
  `session_revocation_pending` 与 `session_revocation_reconcile_total{result}`。
- 修订：F03-07 将本实例的批次大小与共享 outbox 的总量、到期数分开。启用指标时每轮在处理前做一次有超时的聚合查询，失败沿用旧快照，不改变补偿结果。见[指标说明](../metrics.md#会话吊销补偿revocation)。
- 相关：[ADR 0003](0003-n8-audit-same-tx.md)、[会话](../session.md)、[架构](../architecture.md)、[Redis 键](../redis-keys.md)、[OpenAPI](../api/openapi.yaml)

## 背景

后台改角色/禁用用户时，业务变更写 DB、会话与 token 吊销写 Redis，两者无法同事务。
原实现是「事务提交后尝试吊销，失败只记日志并返回 `sessions_revoked=false`」：

- 吊销失败后没有任何持久化记录，进程重启即彻底丢失；
- 鉴权侧只信任 JWT 里的 `role` claim（`middleware.RequireRole`），因此 Redis 恢复后，
  被降权用户的旧 token 仍能访问 `/admin`（单设备、多设备、`redis_fail_open=false` 均复现）。

验收要求两条，且明确「仅加重试不能满足第二条」：

1. 吊销失败能持久化重试，进程重启不丢；
2. 补偿完成前，已降权用户的旧令牌不能通过敏感路由。

首版实现（同日落地的 outbox + 每 30s 重试）在评审中暴露了三个必须一起修的设计缺陷，
本 ADR 记录修订后的最终设计：

- **P1 旧任务删除新请求**：行以 `user_id` 为主键，旧任务收尾的 `Delete(user_id, version)`
  一旦撞上「删除后重新登记」，版本又从 1 开始，就会把新请求一起删掉，新会话再也没人吊销；
- **P2 重试误踢新登录**：`RevokeAll` + 执行时刻 `time.Now()` 不具备「重复执行无害」性质，
  重试/多副本会把权限变更之后重新登录的合法会话删掉；
- **P2 删除失败不被退避**：只给吊销失败推进 `next_attempt_at`，删除失败的行会永远到期，
  持续占满批次名额，饿死后续任务；
- **P3 同秒新登录拿不到鉴权**：会话删除按毫秒边界，而 access 校验按秒级 `iat` 比较，
  边界同一秒内、边界之后的新登录出现「Validate 通过、CheckAccess 拒绝」，且原票不会自愈。

## 决策

### 1. 吊销请求与管理事务同库持久化（outbox，带版本与边界）

表 `pending_session_revocations`（PG `000009`、MySQL `000006`）：

| 列 | 语义 |
|----|------|
| `user_id` (PK) | 同一用户只保留最新一条请求 |
| `request_id` | 任务身份，每次登记换新；删除/记账必须带它 |
| `version` | 每次变更 +1，仅用于排障（删除后重新登记会回到 1，不能承担身份） |
| `boundary_at` | 本次吊销的固定失效边界（登记时刻，毫秒精度） |
| `requested_at` / `attempts` / `last_attempt_at` / `last_error` | 排障 |
| `next_attempt_at` | 到期时间，失败后按退避推迟 |

- `UserAuditTxRunner.WithUserAuditTx` 的闭包签名扩展为
  `fn(UserRepo, AdminAuditRepo, PendingRevocationRepo)`：改角色/状态、写审计、登记吊销
  在同一事务内完成。回滚时三件事一起回滚——变更没落地就不该留下补偿任务。
- `Upsert` 是「换发 `request_id` + 推进 `version`」而不是插入新行，返回落库后的完整任务。
  两种方言各用一条语句实现（PG `ON CONFLICT ... RETURNING`、MySQL
  `ON DUPLICATE KEY UPDATE` + 同事务回查），由 `bunstore.Dialect` 收敛：
  不能用「先 UPDATE 再 INSERT」，并发下两个事务都会 UPDATE 0 行然后撞唯一键，
  而 PG 里失败语句会把整个事务打成 aborted。
- 提交后立即用**本次返回的**任务吊销；成功则 `Delete(user_id, request_id)`，
  失败则保留行并返回 `sessions_revoked=false`。
- 为什么身份必须用 `request_id` 而不是 `version`：worker A、B 可能都持有版本 1；B 完成
  吊销并删除行后，同一用户的新变更重新插入，版本又从 1 开始，A 随后的条件删除会把这条
  新请求删掉（RecordAttempt 同样会误改新行）。`request_id` 每次登记都换新，删除后重建
  也不会重合，因此不引入完整 `token_epoch` 也能闭合这个缺口。

### 2. 吊销的失效边界固定，且会话与 token 用同一边界

- `boundary_at` 在事务内取（`time.Now()`），不随重试变化。
- 会话：`session:{sid}` 的值从 `uid` 改为 `uid|createdUnixMs`，新增
  `Store.RevokeAllBefore(userID, cutoff)`，在单条 Lua 脚本内枚举、判新旧、删除：
  只删 `created <= cutoff` 的会话，之后创建的新登录原样保留。旧格式（纯 `uid`）
  按 `created=0` 处理——一定可吊销，方向安全。单设备模式同理，只删指针指向且
  创建于边界之前的会话，避免删掉并发新登录刚写入的指针。
- access token：`revoke:uid` 写入 `boundary_at` 的 **Unix 毫秒**，用 Lua「取大值」写入，
  保证乱序任务不会把边界推回过去（推回会让已失效的 token 重新通过比较）。
- 鉴权侧（`CheckAccess`）按「**会话创建时间** <= 边界」判新旧，而不是 token 的 `iat`：
  `iat` 只有秒级精度，用它和毫秒边界比较会让「边界 .100、新会话 .500」这种同秒新登录
  出现 `Validate` 通过、`CheckAccess` 却拒绝的撕裂（用户必须换票）。会话创建时间与边界
  同为毫秒，且本次 MGET 已经读到会话值，不增加往返。只有无 `sid` 的历史 token 没有会话
  可查时，才退回 `iat` 比较（秒级截断，更保守）。
- 兼容：读取 `revoke:uid` 时小于 1e12 的值按「秒」换算成毫秒，避免升级瞬间已存在的
  吊销键被理解成 1970 年而失效。

### 3. 失败任务退避，调度只取到期任务

- `List(now, limit)` 只返回到期任务（`next_attempt_at <= now`），按
  `next_attempt_at, requested_at` 正序。
- **任何失败**（Redis 吊销失败、待办删除失败）都走同一条记账路径：
  `next_attempt_at = now + min(30s × attempts, 10m)`。只给吊销失败退避不够——
  删除失败的行同样永远「到期」，会一直占满批次名额，把后面的健康任务饿死。
- 不做「多轮游标」：退避 + 到期过滤已能保证公平，且实现与排障都更简单。

### 4. 后台补偿器（`internal/revocation.Compensator`）

- `Run(ctx)`：启动即补偿一次（重启前积压的任务不必再等一个周期），之后每 30s 一轮；
  每轮有独立超时（默认 30s，可覆写）；由 `App.New` 启动、`App.Close` 取消并等待
  `Done()`（5s 兜底）后才关闭 DB/Redis。
- 每轮 `List → RevokeUser(user, boundary) → Delete(user, version)`；
  失败只 `RecordAttempt(user, version, …, next_attempt_at)` 并等下一轮。
- 单轮上限 100 行；多副本部署时每个副本都会跑，重复吊销因边界固定而幂等。

### 5. 敏感路由以数据库角色为准

- `adminservice.Service.Authorize(ctx, userID) (role, error)`：查 DB 的 `role`/`status`；
  账号不存在 → `unauthenticated`，已禁用 → `account_disabled`，DB 故障 → `internal`。
- `middleware.RequireRoleDB(lookup, roles...)` 挂在 `/admin`：先回查 DB，再判断
  - 帐号禁用/不存在 → 403/401；
  - DB 角色与 token 里的 `role` claim 不一致（已降权/提权）→ 403，要求重新登录换票；
  - DB 查询失败 → 500（fail-closed，不回退到只看 JWT）；
  - 通过后把 DB 角色写回上下文，后续 handler 只能看到权威值。
- 代价：每个 admin 请求多一次 DB 查询。管理面请求量低，换来「补偿完成前也不放行」，
  这正是验收第 2 条的落点。普通业务路由不查 DB，仍只依赖 JWT + Redis 会话状态。

## 影响与取舍

- `repo.Storage` 方法集新增 `PendingRevocations()`，`TestStorageContractIsFrozen` 同步更新；
  service/http 只依赖窄接口，没有扩散到 handler。
- 会话值格式变化（`uid|createdMs`）是新旧版本共存时唯一需要留意的点：
  旧值可读（按最旧处理），新值对旧代码不可读（旧代码拿整串和 uid 比较会判为无效 →
  拒绝方向安全，滚动发布期间表现为强制重新登录）。
- 鉴权语义从「token 的 iat 早于边界」变为「会话创建时间早于边界」：同一会话内刷新得到的
  新票也随会话一起失效（这正是全端吊销的目的），而边界之后的新登录完全不受影响。
  例外只保留在没有 sid 的历史 token 上（退回 iat 比较）。
- `sessions_revoked=false` 的语义为「此刻未吊销、已持久化待补偿」；补偿使用固定边界，
  不会把之后的新登录踢掉，因此调用方不应重试吊销。
- 时钟：边界来自应用时钟，会话创建时间也来自应用时钟。多实例时钟偏差可能让
  「刚好在变更后几秒内」的新会话被误判为旧会话（该用户重新登录即可），
  但不会出现漏吊销。
- NEXT-01（2026-12-17）：改密与验证码重置密码复用同一 `PasswordWriter`，通过新增的
  `repo.UserRevocationTxRunner.WithUserRevocationTx` 原子更新密码并登记任务，不写管理员审计。
  `repo.Storage` 同步嵌入该窄接口；未注入执行器时写操作失败，禁止退回非事务写入。
  哈希计算和验证码消费在事务外；事务闭包仅做 DB 操作，支持 MySQL 死锁重试。
  事务失败时密码与任务一起回滚；验证码已经消费，需重新获取。
  提交后按任务固定边界立即吊销，Redis 失败保留任务；后台启动扫描及退避重试不变。
  两种接口均返回 `data.sessions_revoked`：false 表示密码已生效且任务已持久化，
  无需重复改密；普通路由的旧会话在补偿完成前可能仍有效，不承诺故障期间立即失效。
  重置密码的成功 `data` 从 null 扩展为对象，调用方应读取该字段。
  吊销成功但删任务失败时返回 true，补偿器后续按同一边界幂等清理。
- 未选择的其他方案：
  - **只在 JWT 里加角色版本号**：等价于「查 DB」，但要额外维护版本推进，且覆盖不了会话失效。
  - **把会话状态迁到 DB**：鉴权热路径全落 DB，读写放大；outbox 只让低频权限变更落库。
  - **仅加重试（无持久化）**：进程重启即丢，不满足验收 1。
  - **多轮游标解决饿死**：需要额外的游标状态与跨实例协调，退避 + 到期过滤更简单且可观测。

## 回归用例

- P1：`TestCompensator_StaleTaskDoesNotDeleteNewerRequest`（旧任务收尾必须成为空操作，
  新任务下一轮完成吊销）；conformance `UserAuditTxPendingRevocationUpsertIsIdempotent`
  在两种方言上验证「删除后重建 request_id 必须换新、旧 request_id 删不掉新行」。
- P2（误踢新登录）：`TestCompensator_RetryKeepsSessionsCreatedAfterBoundary`（清理失败 →
  重新登录 → 重试只作用于旧边界）；`TestRevoker_KeepsSessionsAfterBoundary`、
  `TestRevoker_BoundaryOnlyMovesForward`、`TestStore_MultiDevice_RevokeAllBeforeKeepsNewerSessions`、
  `TestStore_SingleDevice_RevokeAllBeforeKeepsNewerSession`、`TestStore_RevokeAllBefore_LegacyValueIsRevoked`。
- 调度公平：`TestCompensator_FailingTaskDoesNotStarveOthers`（吊销失败）与
  `TestCompensator_DeleteFailureAlsoBacksOff`（删除失败）——批次=1 时失败任务退避后，
  健康任务下一轮必被处理。
- P3（同秒新登录）：`internal/session` 的 `TestStore_CheckAccess_SameSecondNewLogin`
  （注入固定时钟构造边界 .100、会话 .500，同时断言 `Validate` 与 `CheckAccess` 都通过）。
- 验收②：`TestAdminRoute_RejectsStaleRoleToken` / `_RejectsDisabledAccount` /
  `_FailsClosedWhenLookupFails`、`TestRequireRoleDB_*`、`TestAuthorize_UsesDatabaseState`。

### NEXT-01 回归覆盖

- `PasswordWriter`：开启事务、密码写入、任务写入失败均不吊销；任务写入失败回滚密码；
  Redis 失败保留任务，重建补偿器后完成吊销并保留边界后的会话；删除失败可重试，旧任务不删新请求。
- 改密 / 验证码重置 service：任务入库失败回滚密码、不动会话；验证码已消费不恢复；
  重置吊销失败返回 false 且密码生效；未装配改密执行器时拒绝写入。
- HTTP / OpenAPI：重置返回 `sessions_revoked` 的 true/false 两条分支，成功响应结构与文档一致。
- PostgreSQL / MySQL 共享 conformance：`PasswordRevocationCommit`、
  `PasswordRevocationOutboxFailureRollsBack`（真实外键失败）、
  `PasswordRevocationCallbackFailureRollsBack`（两次写入后主动回滚）。
- 现有双引擎 E2E 的 `TestResetPassword` 增加成功响应中 `sessions_revoked=true` 的断言。

### NEXT-03：单应用实例重启验收

`backend/e2e` 的 `TestChangePassword_RevocationRecoversAfterRestart` 使用独立数据库，避免套件
共享应用的补偿器抢先处理任务。只对旧应用的 Redis 客户端注入目标用户的吊销写入故障，不阻断
鉴权读取或新会话登记。测试确认改密返回 `sessions_revoked=false`、待办已落库、旧会话仍在线，
随后用新密码登录，生成边界后的会话。

关闭旧应用，再用同一数据库和 Redis 命名空间启动新应用。不手动调用补偿器，不修改任务状态；
在短于默认轮询周期（30s）的窗口内，断言任务由启动扫描清理、旧 access/refresh token 均被
拒绝、新 access/refresh token 仍可用。现有 PostgreSQL E2E 和 MySQL E2E 作业都会执行此用例。
该测试验证应用实例重新装配，不模拟 Redis 数据丢失、操作系统级强杀或多副本并发。

吊销仓储统一将登记边界、到期查询与重试记账参数转为 UTC，避免 MySQL `DATETIME(6)`
写入本地时间、按 UTC 读回时产生偏移。双数据库共享用例 `RevocationTimestampsPreserveInstant`
混用 UTC 与固定 UTC+8 时间，验证边界往返、到期过滤和失败退避不改变实际时刻。

### NEXT-06：多副本并发补偿验收

[`TestRevocationReplicas`](../../backend/e2e/revocation_replicas_test.go) 在 PostgreSQL 和 MySQL 上分别使用独立的测试库，两个副本共享同一 outbox 和 Redis 命名空间，连接池相互独立。

- `live-app-handoff`：A 改密后即时吊销失败，B 启动扫描完成补偿。A 仍在线时就应拒绝旧 access；A 下线后，B 拒绝旧 access/refresh，保留边界后新登录的会话。
- `late-success` / `late-failure`：在 A 读完任务后暂停，B 完成同一任务并为同用户登记新请求。两条记录的版本号相同但 `request_id` 不同。A 恢复后的删除或失败记账都不能影响新任务；B 再次执行时，只吊销新边界及之前的会话。
- `worker-exit`：A 读完任务后被取消，未处理任务由 B 完成。并发时序通过通道控制，不依赖两个轮询周期恰好重叠。

`TestShutdownWaitsForInFlightCompensator` 使用真实补偿循环和可暂停的仓储读取，验证收到取消后，`App.Shutdown` 等到在途补偿退出才关闭数据库与 Redis。此用例不模拟操作系统强杀。
