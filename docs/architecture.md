# 架构与分层约定

本文描述本仓库作为**通用脚手架**时的分层方式。新业务按同一套路扩展，避免 handler 直连 SQL、避免跨层泄漏。

## 请求链路

```text
Client
  → internal/http（Router + Middleware + Handler）
  → internal/service（业务用例）
  → internal/repo（数据访问接口）
  → internal/repo/factory（按 DB_DRIVER 装配具体实现）
  → internal/repo/bunstore（PostgreSQL/MySQL，bun + 方言策略）
  → Redis / 外部服务（在 service 或 store 层使用）
```

装配发生在 `internal/app/app.go`：调用 `internal/repo/factory.Open` 创建连接与 `repo.Storage` → 构造各 `Service` → 填入 `http.Deps` → `http.NewRouter`。`cmd/seed` 复用同一工厂，不再各自维护驱动分支。

## 目录职责

### `internal/http`

- **只做**：参数绑定、调用 Service、用 `pkg/resp` 返回 JSON。
- **不做**：SQL、复杂业务判断、事务编排。
- 新模块：实现 `http.Module`（模块自己持有 service 与路由级中间件），并追加到 `app.New` 的 `Modules` 列表；`make new-module NAME=<name>` 会生成竖切片并自动完成接线。

路由分组建议：

| 前缀 | 鉴权 | 用途 |
|------|------|------|
| `/api/v1/auth/*` | 无 | 登录、注册、验证码 |
| `/api/v1/user/*` | JWT | 面向终端用户 |
| `/api/v1/admin/*` | JWT + `RequireRole("admin")` | 面向运营/管理 |

管理端模块在 `Module.Register` 中把路由挂到 `/admin` 分组并带上 `middleware.RequireRoleDB`（参考 `AdminModule` 与 `internal/http/module.go`）。

管理操作还有两条跨模块约束：

- **最后一个管理员保护**：`UpdateRole` / `UpdateStatus` 在 repo 内用短事务锁定全部 active admin 行
  （按 `id` 排序 `FOR UPDATE`）后检查并更新；仅当仍存在其他 `role='admin' AND status='active'` 账号时
  才允许降权/禁用，否则返回 `repo.ErrLastAdmin`，service 映射为 409。先查后改或把守卫放回单条 SQL
  都会留下并发窗口，不要把守卫挪回 service。
- **操作审计**：改角色 / 改状态**在同一事务内**向 `admin_audit_logs` 追加一条记录
  （`operator_id`、`target_id`、`action`、`before_value`、`after_value`）。表只追加，不提供 UPDATE/DELETE。
  语义是 **fail-closed**：审计写失败即回滚业务变更并返回 500（不是「变更已生效、审计缺失」），
  同时计入 `admin_audit_write_failed_total{reason}`；before 快照取自事务内的锁定读，不再有事务外预读的竞态。
  详见 [ADR 0003](adr/0003-n8-audit-same-tx.md)、[admin 示例](examples/admin-user-management.md)。

### `internal/service/{module}`

- 定义 `Service` 接口与实现。
- 依赖 `repo` 接口，不依赖具体实现包（`bunstore` 等实现内部完成模型转换）。
- 返回 `error`，语义用 `internal/service/domainerr`（`Code` + 仅供日志的 `Msg`/cause）；
  `pkg/errcode` 是 HTTP 适配层的 wire 词汇，service 层导入会被 `golangci-lint` 的
  depguard 规则 `service-no-errcode` 拒绝（[ADR 0004](adr/0004-domain-error-migration.md)）。
- **领域错误**：Code → HTTP 状态码与 i18n 文案的映射只在 `internal/http/errors.go` 的
  `failDomain` 一处，5xx 会额外记一条带 `request_id` 的错误日志。新增 Code 必须同时加入
  `domainerr.AllCodes`，漏配会被 `errors_test.go` 的映射遍历挡住。
- **门禁与判据**：① Service 接口不出现 `*errcode.Error`；② handler 用 `failDomain`
  而非 `resp.Fail(c, e)` 透传 service 错误；③ 测试用 `domainerr.IsCode` 断言；
  ④ depguard 拒绝 service 层导入 `pkg/errcode`。`ParseUUID` / `ParseUUIDPair` 的
  errcode 变体已删除（只保留 `ParseUUIDError` / `ParseUUIDPairError`），`pkg/errcode`
  仅保留 handler 层仍在使用的条目。

### `internal/repo`

- `types.go`：领域实体（与 DB 解耦的 struct）。
- `user_repo.go`、`todo_repo.go` 等：Repository **接口**（新模块由 `make new-module` 生成 `<name>_repo.go`）。
- `factory/`：唯一装配点，按 `DB_DRIVER` 选择方言并装配 `bunstore`，返回 `repo.Storage`；业务侧不得直接引用具体实现子包。
- `bunstore/`：PostgreSQL/MySQL 生产实现，bun 查询构建器 + `Dialect` 方言策略接缝。
- 分层约束由 `constraints_test.go` 强制：bun 只允许出现在本层；禁止 `bun/migrate`（迁移仍由 golang-migrate 执行）；`factory` 只允许组合根（`internal/app`、`cmd`）引用；`service`/`http` 不得直接依赖 `internal/store`；`repo.Storage` 方法集冻结。

### `pkg/`

- 与业务无关、可被多个项目复制的库：`resp`、`errcode`、`validator`、`request`、`i18n`。

### `internal/auth`

- JWT 签发/解析、OAuth 策略、密码与验证码**工具**（非 HTTP）。
- 认证**流程**在 `internal/service/auth`。

## 新增业务模块（标准步骤）

以模块名 `order` 为例，首选脚手架一步生成：

```bash
make new-module NAME=order
```

脚本（`scripts/new-module.sh` → `scripts/new_module.py`）先校验名称：只接受单个小写字母数字单词（`^[a-z][a-z0-9]*$`），拒绝内置模块保留名（`auth`/`user`/`todo`/`admin`）、已存在的 service 目录与已存在的表名；冲突或生成标记不唯一时直接失败且不改动仓库。随后它按当前两套迁移目录的最大序号生成下一个版本，并同步追加声明式 schema 与以下竖切片：

- **迁移与声明式 schema**：`backend/migrations/<next>_<plural>.up.sql` / `.down.sql` 与 `backend/migrations/mysql/` 下的同名版本，并同步追加 `backend/schema/{postgres,mysql}.sql`；两引擎结构保持同构（dbparity 与 `make schema-drift` 可校验）。
- **Repo**：`internal/repo/<name>_repo.go` 接口、`internal/repo/bunstore/<name>_repo.go` 实现与模型；并在 `repo.Storage`、`bunstore.Store` 暴露 `<Plural>()`，同步更新 `constraints_test.go` 的方法集冻结清单。
- **Service**：`internal/service/<name>/service.go` 与单测，沿用 `domainerr`、`LogSupport`、`pkg/pagination` 约定。
- **HTTP**：`internal/http/user_<name>.go` Handler 与 `<Name>Module`（`/api/v1/user/<plural>`，登录 + 用户级限流），并在 `app.New` 装配 service 与模块。
- **契约与文档**：`docs/api/openapi.yaml` 增补 schema 与 paths；`openapi_schema_test.go` 同步 schemaCase 与查询参数约束用例。
- **测试**：`bunstore` 双方言 SQL 单测、service 单测、handler 测试、`internal/repo/conformance` 套件、`e2e` happy path；conformance 的 `reset`、`Run<Plural>` 入口与 PG/MySQL 两个 harness、HTTP 测试 fake 装配都会自动接线。

生成的模块提供[两种分页接口](examples/todo-module.md#游标分页)：`GET /api/v1/user/orders?page=1&page_size=20` 返回总数；`GET /api/v1/user/orders/cursor?limit=20` 按 `(created_at, id)` 倒序续读，只返回 `items`、`next_cursor`。两者共享 `user_id` 条件和三列复合索引。自定义筛选条件时，应同时更新 SQL 与游标绑定范围，避免混用不同查询的结果。生成器不改写已生成模块。

生成器只在独立的 `// scaffold:<名称>` 标记前插入 Go 代码；OpenAPI 使用 `# scaffold:<名称>`。不再按 Todo、Admin、Audit 的类型名、接口路径、清表 SQL 或用例描述定位。生成后保留标记，供后续模块复用。实体、行模型、fake 实现和数据库声明直接追加到文件末尾。

**升级旧副本时**，请同步下面的标记及 `http/openapi_schema_test.go` 中的 `pageQuerySpecs` / `cursorQuerySpecs(sizeParam)`、`repo/constraints_test.go` 中的 `sort.Strings(want)`。游标模板还依赖 `pagination.CursorPage`、`ParseCursorQuery`、`service.OwnedCursorScope`、`repo.ListPosition`、`seekCreatedAtID` 以及 `repo/bunstore/owned_list_test.go` 中的 `CheckOwnedListSQL`、`backend/e2e/owned_cursor_test.go` 中的 `CheckOwnedCursor`。每个标记在指定文件内只能出现一次，需保留正确的作用域和缩进。缺失或重复会在任何文件写入前报错，不会回退到旧式文本匹配。

| 文件（相对 `backend/internal`） | 标记名与位置 |
|---|---|
| `app/app.go` | `service-imports` 在 import 块内；`services` 在服务构造区；`modules` 在 `Modules` 切片内 |
| `repo/store.go`、`repo/bunstore/store.go` | `repositories` 在 `Storage` 接口内；`repo-accessors` 在包级 |
| `repo/constraints_test.go` | `storage-methods` 在冻结方法名列表内 |
| `http/module.go` | `service-imports` 在 import 块内；`module-types` 在包级 |
| `http/router_test.go` | `test-fields` 在测试结构体内；`test-services` 在初始化字面量内 |
| `http/fakes_test.go` | `service-imports` 在 import 块内；`test-modules` 在测试模块切片内 |
| `http/openapi_schema_test.go` | `service-imports` 在 import 块内；`schema-cases`、`query-cases` 分别位于两个契约用例切片内 |
| `repo/conformance/env.go` | `conformance-reset` 在清表序列中、父表之前；`conformance-suites` 在包级 |
| `repo/conformance/{pgharness,mysqlharness}/conformance_test.go` | 各放一个 `conformance`，在套件调用区 |
| 仓库根目录下 `docs/api/openapi.yaml` | `# scaffold:schemas` 在 `components.schemas` 下；`# scaffold:paths` 在 `paths` 下 |

生成后脚本会自检 `gofmt`、`go build ./...`、目标包 `go test` 与 `go vet -tags=integration`。模板字段当前是占位示例（`title` / `done`），按领域修改表结构、校验、文案与测试；修改表结构后再走 `backend/schema/README.md` 的声明与生成流程。

> **迁移不可变**：已发布的迁移文件不得修改或删除，只允许新增版本。
> CI 的 `Migrations` workflow 比对每个可达的发布快照及 PR / 默认分支推送的事件基准，
> 另从最早可达快照在真实 PostgreSQL 上跑升级回放。详见[迁移不可变闸门](deploy.md#迁移不可变闸门github-侧)。

不依赖脚本时的手动顺序与上述竖切片一致：迁移 + 声明式 schema → repo 接口/实现与 `Storage` 方法 → service → handler 与 `Module`（追加到 `app.New` 的 `Modules`）→ OpenAPI 与契约测试。手写迁移的规则见 [backend/schema/README.md](../backend/schema/README.md)。

## 配置

加载顺序：`.env` → `config/base.yaml` → `config/{APP_ENV}.yaml` → `config/local.yaml`（gitignore）→ 环境变量。

`.env` 只用于本地开发，`gotenv.Load` 不会覆盖系统环境变量。生产环境建议直接使用系统环境变量或部署平台 Secret。

常用变量见 `backend/.env.example`。

以下配置已接入运行时：

- PostgreSQL pool：`database.pool.*`
- Redis pool：`redis.pool_size`
- Redis key 前缀：`redis.key_prefix`
- 日志：`log.level`、`log.format`（字段规范见 [logging.md](logging.md)）
- 分布式追踪：`tracing.*`（traces-only，见 [tracing.md](tracing.md) 与 [ADR 0005](adr/0005-otel-tracing.md)）
- 限流：`rate_limit.per_minute`（IP）、`rate_limit.user_per_minute`（已鉴权 user_id）、`rate_limit.auth_per_minute`（登录/注册按 IP，独立桶）
- CORS：`cors.allow_origins`、`cors.allow_credentials`
- Auth 固定验证码：`auth.mock_code_enabled`
- 多/单设备 Session：`auth.multi_device_enabled`（详见 [session.md](session.md)）
- OAuth：`oauth.dev_mode`、`oauth.providers`（详见 [oauth.md](oauth.md)）

启动时会执行安全校验：生产环境禁止默认 `JWT_SECRET`，禁止启用固定验证码/OAuth 开发模式，且必须显式配置 CORS 来源。

## 登出与会话

会话由 `internal/session` 管理，JWT 携带 `sid`（session_id）。多/单设备行为由 `auth.multi_device_enabled` 控制，完整说明见 [session.md](session.md)。

### 登录

每次登录（含 OAuth）生成新的 `session_id`，写入 access / refresh token 的 `sid` 声明，并在 Redis 注册会话。

| 模式 | 新登录行为 |
|------|------------|
| 多设备（`multi_device_enabled=true`，默认） | 新建 session，各设备互不影响 |
| 单设备（`false`） | 新登录前 `RevokeAll` 踢掉旧会话 |

#### 密码登录失败的等时处理（时序侧信道）

密码登录有三条失败分支：账号不存在、账号存在但无密码（纯 OAuth 账号）、密码错误。实现上分两层把它们拉平：

1. **计算量对齐**：前两条分支对 `dummyPasswordHash` 跑一次 bcrypt，cost 与线上 hash 相同（当前 12），因此「有没有账号」不再决定是否付费。
2. **固定预算填充**：`dummy` 已是 12，但存量用户的 hash 可能仍是旧的 cost 10（升级发生在下一次成功登录时）。这段混合成本期里，真实账号的密码比较比 dummy 快 3/4，足以按耗时区分账号是否存在。因此三条失败分支在返回前统一补齐到 `authservice.LoginFailureFloor`（`1200ms`），**用 sleep 补齐、不加随机抖动**；成功路径不填充（响应码已能区分成败）。

**不变量**：`T = LoginFailureFloor` 必须大于「最慢生产机型上目标 cost 的一次 bcrypt + 一次用户查询 + 两次 Redis 往返 + 调度抖动」。

- 换机型（更慢的 CPU/更小的配额）、调高 `auth.PasswordHashCost`、或更换哈希算法，都必须重新校准 `T`；`TestLoginFailureFloorIsConservative` 会在 cost 被调高而 `T` 未跟进时失败。
- 校准方式：在生产最慢机型上对 cost 12 的 hash 做一次 `bcrypt.CompareHashAndPassword` 并叠加 DB/Redis 观测耗时，取该值的 1.5–2 倍作为 `T`。

**残余限制**：

- 填充的安全性完全依赖 `T` 的保守性。若某台机器慢到单次真实比较超过 `T`，填充会被「穿透」，差异重新暴露——此时 `padLoginFailure` 会打一条 `login failure latency exceeded floor` 的 warn（带 `floor`/`elapsed`），应据此上调 `T`。
- `T` 是常量而非配置项，避免部署时被误调到不安全的值；调整需改代码并走评审。
- 只覆盖密码登录。验证码登录与 OAuth 登录没有 bcrypt 成本差异，不需要填充。验证码登录在验证码有效但账号不存在时返回 404 `err_user_not_found`，与验证码错误的 400 `err_invalid_code` 不同码——但该分支只有持有该手机号/邮箱的有效一次性验证码才可达，归属已证明，不构成匿名枚举 oracle；OAuth 登录没有账号存在性分支。

**已知代价（有意的取舍，不是实现缺陷）**：

- **真实用户的失败体验变慢**：输错密码的响应从 60–400ms（取决于机型与 hash 的 cost）变成约 1.2s。这是把「失败路径耗时不可区分」放在「单次失败的手感」之上的结果；一起成功登录不受影响。若某个部署更看重失败响应速度，只能通过降低 `T` 来换，代价是时序侧信道重新变窄而不是消失——需要显式评审。
- **失败请求会多占资源**：每个失败请求在补齐期间要占用一条连接、一个 goroutine 和一个 timer 约 1.2 秒。分布式攻击下这会被放大（N 个并发失败请求 ≈ N 个 goroutine·1.2s）。当前的缓冲是更严的登录/注册专用限流（`rate_limit.auth_per_minute`，默认 20/min/IP，见「配置」与 N-9）：限流先于填充生效，超限请求直接 429，不会进入等待。这也意味着**不要**为了「省资源」把限流额度调回公共桶的量级——两者是一组配套的控制。

### 刷新

`POST /api/v1/auth/refresh` 轮换 refresh token 时**保持同一 `sid`**，不新建 session。旧 refresh token 写入黑名单。

### 登出

`POST /api/v1/auth/logout` 需提交 `refresh_token`，服务端会：

1. 将 refresh token 写入 Redis 黑名单（后续 Refresh 拒绝），TTL 等于这张票的剩余有效期。
2. 吊销当前 `sid` 对应 session（**仅当前设备**；多设备下其他设备不受影响）。

伪造/乱码或已过期的 `refresh_token` 是**幂等空操作**：它本来就换不到新 token，服务端不再为它生成黑名单 key。

### 全端吊销（改密 / 禁用）

改密（`PATCH /api/v1/user/password`）、验证码重置密码或后台禁用用户时：

1. 业务变更与吊销任务同事务提交，提交后用 `RevokeAllBefore` 吊销固定边界之前的 session。
2. 写入用户级 `revoke:uid:{user_id}` 时间戳，`Auth` 中间件比对 token 的 `iat`。
   所有入口都写「任务边界」（登记时刻，毫秒），鉴权侧按会话创建时间判新旧。
   注意：有 `sid` 时以会话创建时间为准，token 的 `iat` 只作为无会话历史票的兜底。

普通登出**不再**写 `revoke:uid`，避免多设备模式下误伤其他设备。

**改密 / 重置密码 / 后台改角色 / 禁用的吊销补偿（ADR 0006）**：吊销写在 Redis，角色/状态写在 DB，两者
无法同事务，因此采用「事务内登记 + 提交后吊销 + 后台重试」：

1. 业务事务内更新密码，或改角色/状态并写审计，同时 upsert 一行 `pending_session_revocations`
   （主键 `user_id`，同一用户只保留最新一条；每次变更换发 `request_id`、推进 `version`，
   并记录毫秒精度的 `boundary_at`）。事务回滚时这行也一起回滚——变更没落地就不该留下补偿任务。
2. 提交后立即用本次任务的**身份、版本与边界**吊销；成功则按 `request_id` 删除该行，
   失败则保留，响应返回 `sessions_revoked=false`。
3. `internal/revocation.Compensator` 每 30s（启动时先跑一次）扫一遍**到期**任务
   （失败后按 `30s × attempts` 退避，封顶 10 分钟；吊销失败与删除失败同样退避），
   重试吊销并清除；进程重启不影响。每轮有独立超时（默认 30s），停机时 `App.Close`
   先取消循环并等待在途轮次退出（5s 兜底）再关闭 DB/Redis。
4. 吊销带固定边界：只删边界之前创建的会话；`revoke:uid` 写同一毫秒边界，鉴权侧按
   「会话创建时间 <= 边界」判定（不看秒级 `iat`）。因此重试与多副本重复执行都不会踢掉
   边界之后的新登录，旧任务收尾也不会删掉同一用户的新请求（`request_id` 条件）。

**补偿完成前的权限隔离**：`/admin` 路由不再只信任 JWT 里的 `role` claim。
`middleware.RequireRoleDB` 每次请求用 `adminservice.Authorize` 回查 DB 的 `role`/`status`：
账号禁用 → 403；DB 角色与 claim 不一致（已降权）→ 403；DB 查询失败 → 500（fail-closed）。
这样即使 Redis 一直不可用、补偿尚未完成，被降权用户的旧令牌也拿不到管理权限。

### 中间件校验

`Auth` 中间件依次检查：

1. JWT 签名与有效期
2. 用户级 `revoke:uid`（改密/禁用兜底）
3. `sid` 在 Redis 中仍有效

第 2、3 步共用一次 **MGET** 完成（`session.Store.CheckAccess`）：两个键同属一个 key_prefix，
合并后每个已鉴权请求只需 **1 次 Redis 往返**，而不是此前的 2 次（session 旧实现内部还有 SIsMember/GET）。

`/admin` 路由在此之上还有第 4 步：`RequireRoleDB` 回查 DB 角色（见上节「补偿完成前的权限隔离」）。
普通业务路由不查 DB，只依赖 JWT + 会话/吊销状态。

### 行为约定

- **吊销键按 canonical UUID**：`revoke:uid` 与会话键的用户 ID 部分一律先归一化成小写带连字符的 UUID
  （`service.CanonicalUserID`）。写入方（管理端路径参数）与读取方（JWT claim）形式不一致时，
  吊销会写成一把没人读的键，表面成功而旧 token 继续可用。
- **登出失败即报错**：refresh 黑名单或 session 吊销写入失败时返回 `ErrInternal`。
- **权限变更的吊销不会丢**：后台改角色/禁用的吊销请求与管理事务同库持久化
  （`pending_session_revocations`），Redis 故障恢复后由补偿器完成；响应里的
  `sessions_revoked=false` 只表示「此刻还没吊销」，不表示「以后也不会吊销」。
- **敏感路由以 DB 角色为准**：`/admin` 每次请求回查 DB 的 `role`/`status`，
  不信任可能过期的 `role` claim；DB 不可用时拒绝（500），不回退到只看 JWT。
- **吊销检查的 Redis 故障策略可配**：由 `auth.redis_fail_open` 决定。开发默认 `true`（Redis 宕机时 `revoke:uid` / session 检查放行并打 Warn，避免缓存故障拖垮本地调试）；生产在 `config.Validate()` 中强制为 `false`（fail-closed，宁可 503 也不放行无法确认的 token）。

Redis 键说明见 [redis-keys.md](redis-keys.md) 第 2、7 节。

## OAuth

生产环境通过 `internal/oauth` 校验各平台 token（微信 / Apple / Google），开发模式（`oauth.dev_mode=true`）允许仅传 `open_id` 跳过远程校验。

```json
{
  "grant_type": "oauth",
  "provider": "wechat",
  "open_id": "wx_openid_xxx",
  "access_token": "..."
}
```

流程：按 `provider` 校验 token → 用 `open_id` 查 `user_oauth` → 已绑定则登录 → 未绑定则自动建用户并写入绑定记录。

详见 [oauth.md](oauth.md)。生产环境须关闭 `oauth.dev_mode` 并配置各平台 `client_id` / `app_id`。

## 中间件顺序

`RequestID` → `Tracing(可选)` → `Metrics` → `SecurityHeaders` → `I18n` → `Zap` → `Recovery` → `Safe` → `Timeout` → `CORS` → 路由分组限流（公开分组 `PublicRateLimit(IP)`，敏感认证路由再叠加 `AuthRateLimit(IP)`；已鉴权分组 `Auth` → `RateLimitByUser(user_id)` → `RequireRoleDB`）。

`Tracing` 只在 `tracing.enabled=true` 时挂载，位置紧跟 `RequestID`：span 必须先于访问日志与业务中间件建立，
日志才能从 ctx 读到 `trace_id`/`span_id`（见 [tracing.md](tracing.md)）。

`Timeout`（`app.request_timeout`，默认 5s）为每个请求挂上 ctx 超时：ctx 透传到 pgx / go-redis，阻塞查询会随超时退出；
`resp.Fail` 在 ctx 已超时时统一改写为 503，避免把“依赖超时”误报成 500。它位于访问日志之内、业务中间件之外，
保证 503 被访问日志记录且带上 CORS 头。

同一条中间件支持按路由模板覆盖预算（`middleware.RouteBudget`），目前只有 `/api/v1/auth/send-code`
用 `app.send_code_request_timeout` 放宽：它同步外呼短信/邮件网关，全局 5s 装不下内层超时之和。
覆盖必须发生在**创建 ctx 之前**——`context.WithTimeout` 只能缩短、不能延长已有 deadline，
在这条中间件之内再套一层更大的 `Timeout` 是静默无效的。

`CORS` 必须在 `RateLimit` 之前：429/503 也是浏览器要读取的响应，缺少 `Access-Control-Allow-Origin` 时前端只能看到 CORS 报错；预检 `OPTIONS` 由 CORS 直接 204 结束，不占用 IP 限流配额。

## 路由模块化注册

`/api/v1` 下的业务路由由 `[]Module` 逐个注册，而不是在 `router.go` 里写死：

```go
// internal/http/module.go
type Module interface {
	Name() string
	Register(v1 *gin.RouterGroup) error
}

// internal/app/app.go
Modules: []internalhttp.Module{
	internalhttp.AuthModule{Svc: authSvc, PublicRateLimit: publicRateLimit, AuthRateLimit: authRateLimit},
	internalhttp.UserModule{Svc: userSvc, Auth: authMiddleware, RateLimit: userRateLimit},
	internalhttp.TodoModule{Svc: todoSvc, Auth: authMiddleware, RateLimit: userRateLimit},
	internalhttp.AdminModule{Svc: adminSvc, Auth: authMiddleware, RateLimit: userRateLimit, RoleLookup: adminSvc.Authorize},
	// scaffold:modules
},
```

新模块用 `make new-module NAME=<name>` 生成时，脚本会在 `app.New` 的 `Modules` 列表自动追加一项；手动接入时在 `http` 包实现 `Module`（持有自己的 service 与路由级中间件），再在 `Modules` 追加即可。`Deps` 只保留全局共享依赖，`router.go` 不必再改；模块缺依赖时 `Register` 返回错误，启动阶段即失败。

## 健康检查

- `/health`：轻量存活检查，只说明进程可响应。适合 **liveness** 探针。
- `/ready`：就绪检查，**并发** ping PostgreSQL 与 Redis（共享 2s 预算），逐项返回结果，适合 **readiness** 探针。K8s 示例见 [deploy.md](deploy.md) 第四节与 `deploy/k8s/`。

## 工程化命令

根目录提供 `Makefile`（从零启动的完整路径与排错见[从零启动手册](getting-started.md)）：

```bash
make compose-up
make migrate-up
make run
make test
make cover                    # -race 单测，生成覆盖率文件并检查门槛
make coverage-check           # 只复查现有 backend/coverage.out，不重新运行 Go 测试
make docs-check               # 检查 Markdown 仓库内引用和本机路径
make build
make new-module NAME=<name>   # 生成新业务模块竖切片
make schema-drift             # 迁移链与声明式 schema 漂移检查（需两库已迁到 HEAD）
make lint                     # 含 integration build tag 的第二遍扫描
```

CI 位于 `.github/workflows/ci.yml`，会校验 `go.mod`/`go.sum` 是否与 `go mod tidy` 结果一致、**OpenAPI 契约**、运行测试并构建后端。带 `-tags=integration` 的集成/E2E 测试需本机 Docker（`make test-integration`、`make test-e2e`）。

`make cover` 和 CI 的 `backend` 作业对同一份 `go test -race -covermode=atomic` 报告执行 `make coverage-check`。按语句数加权，未四舍五入的实际值必须达到以下下限；任一核心包缺失或没有可计数的语句也会失败。数据库集成和 E2E 不合并计入。

| 范围（包名相对 Go module，不含子包） | 覆盖率下限 |
| --- | ---: |
| 全部 Go 包合计 | 70% |
| `internal/auth`、`internal/oauth`、`internal/metrics` | 各 85% |
| `internal/session`、`internal/revocation`、`internal/service/admin` | 各 80% |
| `internal/service/auth` | 75% |
| `internal/repo/bunstore` | 40% |

下限集中在 `scripts/check_coverage.py` 的 `MINIMUM`。`make rename` 后自动识别新模块名；若主动裁剪核心包，请同步调整清单。`bunstore` 的门槛为连续生成两个模块留出余量。新模块的仓储代码也计入分母，扩展时应同步补充无容器测试。

每次 push / PR 还会并行执行 `shellcheck`（所有 Git 跟踪的 `.sh`）与 `actionlint`（工作流及内联 shell），两者都不需要构建 Go 或启动容器。使用 ShellCheck 0.12.0 和 actionlint 1.7.12 在根目录复测：

```bash
git ls-files -z -- '*.sh' | xargs -0 shellcheck --format=gcc --
actionlint -shellcheck "$(command -v shellcheck)"
```

修改文档后，在仓库根目录运行 `make docs-check`（Git、Python 3.9+，只用标准库）。它与 CI `lint` 作业使用同一入口，检查 Git 工作区内未被忽略的 Markdown 文件，包括本地新增文件。已跟踪文档若链接到未跟踪文件，检查会失败；请将链接目标一并加入 Git，避免 CI 干净检出时断链。支持行内链接、图片、引用定义、`#` 标题锚点和源码行号；代码示例中的链接不解析，但仍检查本机路径。外部网址不联网验证。错误按 `文件:行号` 输出。

影响用户、部署或兼容性的改动应同步写入 [CHANGELOG.md](../CHANGELOG.md) 的「未发布」部分。接口字段和环境变量的对应关系仍由 OpenAPI 契约测试和 `TestEnvVarsDocumented` 检查。

## 多端与子服务（当前不存在）

仓库目前只有 `backend/` 一个可运行服务，**没有** `frontend/`、`apps/node/`、`apps/python/` 目录。
需要多端或异构子服务时，再按下面的职责边界新建，不必一次写满：

- `frontend/`：只调 `backend` HTTP API。
- `apps/node/`：BFF、WebSocket；对前端暴露，可再调 backend。
- `apps/python/`：算力密集任务；由 backend 通过 HTTP/RPC 调用，对前端透明。

新建前请同步更新本节与部署文档，避免文档继续承诺不存在的目录。

## 内置示例：Todo 模块

仓库自带可运行的 **Todo CRUD**（`internal/service/todo`），走完整分层链路。用于：

- 对照阅读完整竖切片（新模块骨架请用 `make new-module NAME=<name>` 生成）
- 验证迁移、repo 访问、登录鉴权是否正常

接口说明与 curl 示例见 [examples/todo-module.md](examples/todo-module.md)。下游项目可移除示例代码，保留历史迁移及上述生成标记（见示例文档的删除说明）；本项目已决定保留并迁移示例（[迁移记录](archive/db-migration-todos.md) T0-3）。

## 与具体项目的关系

本仓库**不绑定**某一产品名或学科。实现时按上文步骤新建 `internal/service/{yourmodule}`，不要修改脚手架已有的 auth/user 核心表语义，除非你有意升级全平台用户模型。
