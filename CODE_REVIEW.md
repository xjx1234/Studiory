# Studiory 后端脚手架：代码评审、问题清单与演进建议

> 评审时间：2026-11-25　范围：`backend/`、`docs/`、`deploy/k8s/`、`docker-compose.yml`、`Makefile`、`.github/workflows/`
> 方法：通读全部手写代码（排除 `sqlc/gen`）与文档、CI、部署清单；**本机未安装 Go，未执行 `go build` / `go test` / `make lint`**，以下结论均来自静态阅读，涉及行为的部分已标注依据。
> 复核（2026-11-25，第二批改动后）：见下方「零、复核结果」。结论先行——**19 条中仅 P1-2 已修复，P1-1/P1-3~P1-6 与 P2-1~P2-13 全部未动**；本批改动质量高，但引入了 1 处约定违反与 2 处低危口径偏差。
> **全量复核（2026-11-27，HEAD `c287361`）：见「七、全量复核」——以该节为准**；历史批次里「未动」的判定只作过程记录，已修复条目统一在 7.1 汇总，不再重复展开。

---

## 零、复核结果（第二批改动后）

### 0.1 复核范围与方法

- 复核基线为当前 HEAD `39523b7`；`git status` 干净，**无未提交改动**，评审后只有 `39523b7 fix(auth): 手机/邮箱标识统一归一化…` 一个提交改动代码（`git log` 可证）。
- 本机仍无 `go` / `sqlc` / `docker`（已确认），因此本批复核同样是静态阅读，未编译、未跑测试；新增测试的断言逻辑已逐段阅读。
- 判定口径：**已修复** = 问题描述的危害在所有写入/读取路径上消失且有测试兜底；**部分修复** = 主路径改好但仍有旁路或口径分裂；**未动** = 现状与首轮描述一致。

### 0.2 逐条判定

| 编号 | 结论 | 依据（当前代码现状） |
|------|------|----------------------|
| P1-1 | **未动** | `repo/mysql`、`migrations/mysql/000001`、compose `mysql`/`api-mysql` profile、Makefile `DB_DRIVER` 分支、CI MySQL job 全部存在；[README.md](file:///Users/pxiong/Code/personal/Studiory/README.md#L11) 仍只写“PostgreSQL 迁移”，`docs/*.md` 全文 0 处 `mysql`，[env-vars.md](file:///Users/pxiong/Code/personal/Studiory/docs/env-vars.md#L33) 仍无 `DB_DRIVER`；[sqlc.yaml](file:///Users/pxiong/Code/personal/Studiory/backend/sqlc.yaml#L1-L10) 仍只有 postgresql 一组 |
| P1-2 | **已修复** | 归一化落在 [strutil.go](file:///Users/pxiong/Code/personal/Studiory/backend/pkg/strutil/strutil.go#L69-L118)，覆盖 `SendCode`/三个验证码键/`loginWithCode`/`findUserByAccount`/`loginAccountID`/`RegisterInput.Canonicalize`/`checkAccountExists`/`cmd/seed`/`SendCodeReq.Validate`；[000005](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000005_identity_canonical.up.sql) 清洗历史邮箱并建 `lower(email)` 部分唯一索引；手机号历史清洗后来单独补在 [000007](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000007_identity_canonical_phone.up.sql)（含撞号预检）；三张单测表 + `canonical_test.go` + PG/MySQL 集成断言齐备。另确认 `UpdateProfile` 只改昵称/头像（[user/service.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/user/service.go#L28-L33)），不存在绕过归一化改邮箱/手机号的旁路，覆盖面完整 |
| P1-3 | **未动** | [token.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/token.go#L57-L104) 的 `Refresh` 仍只校验+签发，无 `Expire` 续期；[session.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/session/session.go#L114-L140) 的“session 键兜底”分支仍在，集合续期副作用依旧隐式 |
| P1-4 | **未动** | [base.yaml](file:///Users/pxiong/Code/personal/Studiory/backend/config/base.yaml#L45) 仍 `access_ttl: 2h`；[config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L220-L328) 的 `Validate` 仍无 access/refresh TTL 关系校验 |
| P1-5 | **未动** | [router.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/router.go#L32-L64) 中间件链无 `Timeout`；[postgres.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/store/postgres.go#L16-L51) 未设 `statement_timeout`/`query_timeout`；[redis.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/store/redis.go#L13-L33) 未显式设读写超时（修正一处：go-redis 默认 3s 读写、5s dial，Redis 侧实际有兜底，**PG 语句超时才是真缺口**） |
| P1-6 | **未动** | [rate_limit.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/rate_limit.go#L96-L112) 仍是 `NewStoreWithOptions` 失败即 `memory.NewStore()`，无日志、无指标 |
| P2-1 | **已修复（2026-12-11）** | Service 接口全部改返回 `error` + `internal/service/domainerr`；handler 统一走 `failDomain`（[errors.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/errors.go)）；`ParseUUID`/`ParseUUIDPair` 的 errcode 变体已删，depguard `service-no-errcode` 禁止 service 层导入 `pkg/errcode`（[ADR 0004](file:///Users/pxiong/Code/personal/Studiory/docs/adr/0004-domain-error-migration.md)） |
| P2-2 | **已修复** | `LogInternal` 增加 `ctx` 参数，从 `pkg/reqid` 取 `request_id`；`RequestID` 中间件在 `c.Next()` 前注入 request context（[logging.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/logging.go#L24-L35)、[request_id.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/request_id.go)） |
| P2-3 | **已修复（2026-12-15）** | 按 [ADR 0005](file:///Users/pxiong/Code/personal/Studiory/docs/adr/0005-otel-tracing.md) 落地 traces-only 接入：`internal/telemetry` 持有 provider + otelgin 中间件 + 日志 `trace_id`/`span_id`（[access_log_fields.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/access_log_fields.go)、[logging.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/logging.go)），DB 埋点在 bun 缝（bunotel，PG/MySQL 共用）而非 pgx QueryTracer，Redis 用 redisotel 且关闭 `db.statement`；配置 `tracing.*` + 校验；`App.Close` 5s flush。提交 `5ced102..a068d7e`，CI run `49455286386` 六 job 全绿；复核修复 `0295afe`（endpoint 解析 fail-fast、URL 省略路径补 `/v1/traces`、拒绝 NaN 采样率）+ `00382c7`（文档同步），CI run `49459076356` 六 job 全绿；第二轮复核修复 `497df0a`（IPv6 zone `host:port`、`http://` URL 生产明文 Warn）+ `0b30a86`（文档同步），CI run `49463257026` 六 job 全绿 |
| P2-4 | **已修复** | 降权/禁用增加「最后一个 active admin」守卫（SQL 内完成，返回 `ErrLastAdmin`/409），并新增 `admin_audit_logs` 审计表记录操作者/目标/动作/前后值（[admin/service.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/admin/service.go#L145-L270)、[000006_admin_audit_logs.up.sql](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000006_admin_audit_logs.up.sql)） |
| P2-5 | **已修复** | 删除 localhost 兜底（空列表返回无跨域头中间件，避免 `cors.New` panic）；`ExposeHeaders` 增加 `X-Request-Id`；`Validate` 拒绝 `*` + `allow_credentials=true`（[cors.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/cors.go)、[config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L374-L386)） |
| P2-6 | **已修复** | `Validate` 现校验 `access_ttl < refresh_ttl`（前批）、`redis.key_prefix` 非空且不含冒号/空白、Redis 读写超时必须大于 0、`*` + credentials 组合（[config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L283-L300)） |
| P2-7 | **已修复** | 死代码 `postgresReadyCheck` 及其单测已删除，`/ready` 只用 `databaseReadyCheck`（[app.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/app/app.go#L219-L227)） |
| P2-8 | **已修复** | `/ready` 并发执行所有探针（共享 2s 预算），逐项返回 `name`/`ok`/`latency_ms`，任一失败 503，具体错误只写日志（[health.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/health.go#L44-L80)） |
| P2-9 | **已修复** | [architecture.md](file:///Users/pxiong/Code/personal/Studiory/docs/architecture.md#L222-L231) 已注明 `frontend/`、`apps/node/`、`apps/python/` 当前不存在；示例迁移编号改为 `000006_orders`（L64-L68） |
| P2-10 | **已修复** | `[]Module` 模块化注册：`AuthModule` / `UserModule` / `TodoModule` / `AdminModule` 各自持有 service 与路由中间件，`Deps` 只留全局依赖，新增模块只改「实现 Module + app.Modules 追加一项」（[module.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/module.go)、[deps.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/deps.go)） |
| P2-11 | **已修复** | 吊销检查 + session 校验合并为一次 MGET（`session.Store.CheckAccess`），`Auth` 每请求 1 次 Redis 往返；`Auth` 签名随之简化为 `(issuer, sessions, failOpen, logger)`（[session.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/session/session.go#L123-L194)、[auth.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/auth.go#L23-L71)） |
| P2-12 | **未动** | PG [users.sql](file:///Users/pxiong/Code/personal/Studiory/backend/internal/repo/sqlc/query/users.sql#L57-L70) 仍 `ILIKE '%kw%'`，MySQL [store.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/repo/mysql/store.go#L114-L131) 仍 `LIKE '%kw%'`；两边都是 `LIMIT/OFFSET` 深翻页 |
| P2-13 | **未动** | `oauth.wechat.app_secret` 仍只被读取映射（[config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L180)），[env-vars.md](file:///Users/pxiong/Code/personal/Studiory/docs/env-vars.md#L116) 标注“预留”，无代码消费 |

**汇总（第二批时点快照）**：当时已修复 1 / 部分修复 0 / 未动 18，第二批改动只覆盖 P1-2；行内状态随后续批次更新，当前状态见 §7.4 与 §7.6。

### 0.3 这批改动是否引入新问题 / 破坏原有约定

| # | 判定 | 说明 |
|---|------|------|
| N-1 | **违反既有约定（应修）** | [architecture.md](file:///Users/pxiong/Code/personal/Studiory/docs/architecture.md#L70) 明确要求“执行 `migrate up` 后，把新文件加入 `backend/sqlc.yaml` 的 schema 列表”，但 `000005` **没有登记**。当前无功能影响（只含数据清洗+表达式索引，不改表结构，`sqlc generate` 不会产出 diff），但同一次提交就漏掉了这条规则，说明该约定目前只靠人记；下次迁移若含列变更会被静默漏检。修复成本 1 行 |
| N-2 | 新引入的口径不一致（低） | `SendCode` 现在接受 `+86 138-0013-8000`（[auth.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/auth.go#L76-L93)），但 `RegisterReq.Phone` / `LoginReq.Phone` 仍绑 `phone_cn`（[auth.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/auth.go#L40-L45)、[rules.go](file:///Users/pxiong/Code/personal/Studiory/backend/pkg/validator/rules.go#L11)）只接受裸 11 位 → 同一个号码“能收码、不能注册/登录”。建议二者取齐：要么绑定前先归一化，要么 send-code 也只收裸号 |
| N-3 | **已修复** | 手机号历史清洗不再塞进已发布的 000005，而是新增 [000007_identity_canonical_phone](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000007_identity_canonical_phone.up.sql)：先做撞号预检（RAISE 带出冲突 phone 与 id），再执行三条幂等 UPDATE；[scripts/check_phone_collisions.sql](file:///Users/pxiong/Code/personal/Studiory/scripts/check_phone_collisions.sql) 提供只读预检，`Migrations` workflow 用真实 PG 验证「基线建库 + 脏号码 → up 到 HEAD」 |
| N-4 | 部署说明缺失（低） | `000005` 的 `UPDATE users SET email = lower(btrim(email))` 在历史重复邮箱上会因 `users_email_key` 冲突**刻意中止迁移**（SQL 注释已说明），但 `docs/deploy.md` 没有对应处置说明，滚动发布会表现为“新 Pod 起不来”。建议补一句：先查重、人工合并、再发布 |
| N-5 | 理论边界（可忽略） | `lower(email)` 在 PG 由数据库 locale 决定，Go 的 `strings.ToLower` 走 Unicode 规则；极端非 ASCII（如土耳其语 `İ`）在特定 `lc_ctype` 下清洗结果可能与写入形式不一致。实际邮箱基本都是 ASCII，建议在迁移注释里限定 ASCII 即可 |
| N-6 | 未破坏分层/契约 | 归一化放在 `pkg/strutil` + service 入口，repo/sqlc 查询未改、handler 未写 SQL；OpenAPI 未新增必填或格式约束，契约测试不受影响；migration 编号 `000005` 单调，未与既有文件冲突 |

### 0.4 复核后的下一步（只列差异）

1. 补 `000005` 到 `sqlc.yaml`；顺手统一 `send-code` 与 `register/login` 的手机号入参口径（N-1、N-2）。
2. 阶段 0 剩余项：`/ready` 并发化与死代码清理（P2-7、P2-8）、CORS 收口（P2-5）；TTL 校验（P1-4）、请求/语句超时（P1-5）、限流回退日志（P1-6）已在第三批完成（见 0.5，MySQL 语句超时除外）。
3. P1-1 的“留或删 MySQL”仍需拍板——本批又给 MySQL 增加了一条集成测试（值得肯定），但双栈治理债因此更实，建议尽快定调。

### 0.5 第三批改动（P1-3 ~ P1-6）

- **P1-3 已修复**：明确采用**绝对过期**（[session.md](file:///Users/pxiong/Code/personal/Studiory/docs/session.md) 新增“有效期语义”）；`Refresh` 刻意不续期；`Validate` 只认 `session:{sid}` 键（存在且 userID 匹配），`sessions:uid` 退化为 `RevokeAll` 的枚举索引——集合续期不再复活过期 sid。新增 `TestStore_SessionExpiresAbsolutely`。
- **P1-4 已修复**：`jwt.access_ttl` 默认 `2h → 30m`；`Config.Validate` 增加 `access_ttl > 0`、`refresh_ttl > 0`、`access_ttl < refresh_ttl`，并补齐成功/失败用例。
- **P1-5 部分修复**：新增 `middleware.Timeout`（`app.request_timeout`，ctx 透传 DB/Redis，超时统一 503）；PG 连接下发 `statement_timeout`；Redis 显式读写超时。**MySQL 侧语句超时未实现，随 P1-1 双栈治理一并处理**。
- **P1-6 已修复**：限流 store 降级改为 `logger.Error` + `rate_limit_store_fallback_total{scope}`（metrics 关闭时仍记日志），并提供 `TestRateLimit_RedisUnavailableFallsBackWithObservation`。
- 本批同样**未编译、未跑测试**（本机无 Go）。上方 0.2 表格是第二批的时点快照，其中 P1-3~P1-6 的“未动”结论已被本节取代。

### 0.6 第四批改动（清单 1–6）

- `sqlc.yaml` 已登记 `000005_identity_canonical.up.sql`，sqlc 看到的 schema 与真实迁移序列一致。
- 手机号入参口径统一：`phone_cn` 校验先走 `strutil.NormalizePhone`，register/login 与 send-code 一样接受 `+86 138-0013-8000` 等写法；落库仍是裸 11 位。
- `000005` 增加手机号清洗（去分隔符、剥 `0086`/`86` 国家码），与邮箱清洗同批完成。
- [deploy.md](file:///Users/pxiong/Code/personal/Studiory/docs/deploy.md) 新增「迁移失败处置」：历史重复邮箱/手机号导致迁移中止时的排查 SQL、保留策略、`migrate force` 恢复步骤。
- 删除死代码 `postgresReadyCheck` 及其单测（P2-7）。
- 文档纠正：`frontend/`、`apps/node/`、`apps/python/` 标注为当前不存在（P2-9）；示例迁移编号 `000002_orders` → `000006_orders`。

### 0.7 第五批改动（P2-4）

- **最后一个管理员保护**：`UpdateUserRole` / `UpdateUserStatus` 在 SQL 里加守卫（降权/禁用后必须仍有其他 `role='admin' AND status='active'` 账号），0 行时 repo 返回 `repo.ErrLastAdmin`，service 映射为 `ErrLastAdmin`（30003 / 409）。PG 与 MySQL 双实现，MySQL 用派生表规避 1093。
- **管理审计**：新增 `admin_audit_logs`（迁移 `000006_admin_audit_logs`，同步写入 `sqlc.yaml`），记录 `operator_id`、`target_id`、`action`（`user.role.update` / `user.status.update`）、`before_value`、`after_value`；只追加，外键 `ON DELETE SET NULL` 保留历史。审计写失败不回滚业务变更，记内部错误日志。
- 新增 `repo.AdminAuditRepo`、`Storage.Audit()`、`WithAuditRepo` option；`FakeUserRepo` 补齐同规则守卫，新增 `FakeAuditRepo`。
- 测试：`TestUpdateRole_RejectsDemotingLastAdmin`、`TestUpdateRole_AllowsDemotingWhenAnotherAdminExists`、`TestSetStatus_RejectsDisablingLastAdmin`、`TestUpdateRole_WritesAuditLog`、`TestSetStatus_WritesAuditLog`、`TestSetStatus_AuditFailureDoesNotFailOperation`。

### 0.8 第六批改动（P2-2、P2-5、P2-6、P2-8）

- **P2-5 CORS**：删除 localhost 兜底（空列表返回无跨域头中间件，避免 `cors.New` panic）；`ExposeHeaders` 增加 `X-Request-Id`；`config.Validate` 拒绝 `*` + `allow_credentials=true`。
- **P2-6 配置校验**：新增 `redis.key_prefix` 非空/不含冒号空白、`redis.read_timeout`/`write_timeout > 0` 校验；TTL 与 CORS 组合校验齐备。
- **P2-8 `/ready`**：改为并发探活（共享 2s 预算），响应 `data.checks` 逐项返回 `name`/`ok`/`latency_ms`；失败原因只回显通用文案，底层错误写日志。新增 `resp.FailWithData`。
- **P2-2 日志串联**：新增 `pkg/reqid`；`middleware.RequestID` 在链执行前把 id 注入 request context；`LogSupport.LogInternal(ctx, …)` 自动带 `request_id`，全部 service 调用点已迁移。
- 测试：CORS 兜底移除/暴露头、配置校验新增用例、/ready 逐项结果与并发断言、reqid 与日志字段断言。
- `make lint` 与 `go test ./...` 全绿（本机已具备 Go 工具链）。

### 0.9 第七批改动（P2-10、P2-11）

- **P2-11 鉴权往返合并**：新增 `session.Store.CheckAccess`，用一次 `MGET` 同时读取 `revoke:uid` 与 `session:{sid}`；`Auth` 中间件删除独立的 `GET revoke` 与 `Validate` 调用，签名简化为 `(issuer, sessions, failOpen, logger)`。故障降级日志仍由中间件负责。
- **P2-10 模块化注册**：新增 `Module` 接口与 4 个模块（Auth/User/Todo/Admin），模块自持 service 与路由中间件；`Deps` 只保留 Cfg/Logger/全局限流/健康检查/指标/Modules；`router.go` 循环注册，`validateDeps` 只校验全局依赖。
- 测试：session 包新增 MGET 单次往返断言（go-redis Hook 计数）与吊销/签发时间/session 失效/uid 形式/降级错误用例；鉴权流程测试改为通过真实 `session.Store` 驱动；路由用例统一用 `newTestModules` 组装模块。
- 文档：architecture.md 增加「路由模块化注册」，session.md / redis-keys.md 标注一次往返。

### 0.10 第八批改动（迁移不可变）

- **问题**：`000005` 在发布后被原地追加手机号清洗，执行过旧版的库停在 version 5 不再重跑，清洗静默失效；golang-migrate 只记录 `version` + `dirty`，不存 checksum，不会报错。
- **修复**：`000005` up/down 恢复为 `39523b7` 原始内容（字节级一致），并打基线 tag `migrations-baseline-20261126`；清洗移到 `000007_identity_canonical_phone`，含撞号预检 DO 块与幂等 UPDATE，down 为带说明的 no-op。
- **闸门**：`.github/workflows/migrations.yml` + `scripts/check_migrations_immutable.sh`，以最新基线 tag 为基准，`backend/migrations/**` 只允许新增（A），M/D/R 一律失败；无 tag 时告警跳过（bootstrap）。
- **升级路径测试**：`scripts/migration_upgrade_test.sh` 用最早基线 tag 的迁移建库、写入 `+86 138-0013-8000` 等脏号，再 up 到 HEAD 断言裸号；并验证 force 后重跑幂等、撞号时脚本能报出、000007 预检能中止。
- 文档：deploy.md 拆成「阻塞性迁移的前置检查」与「迁移失败处置（dirty）」，版本号改为按 `migrate version` 输出推导；architecture.md 标注迁移只可追加。

### 0.11 第九批改动（发码链路超时预算，R-1）

- **问题**：`app.request_timeout: 5s` 全局挂在业务中间件之外，而 SMTP 的 5s 建连 + 10s 全流程是包内常量；慢网关下每次发码都以 503 收场，且没有任何启动校验把两层串起来。
  机制上不是「5s + 10s 相加」：`SMTPProvider.deliver` 取 `min(now+send_timeout, ctx.Deadline())`，请求预算比内层小时是**共享**这 5s。
- **顺带挖出（更值得说）**：超时路径上的「回滚冷却与验证码」从未生效——清理用 `_ = s.cache.Del(ctx, ...)` 复用已取消的请求 ctx，go-redis 直接返回 ctx 错误并被吞掉。
  结果是用户没收到邮件、立刻重试被 429 挡 60 秒，脏验证码键还在 Redis 躺 5 分钟，而日配额早在下发前扣掉。邮箱渠道独有（短信无真实 Provider）。
- **修复 1（按路由预算）**：`middleware.Timeout` 支持 `RouteBudget{Path, Budget}`，在**创建 ctx 之前**按 `c.FullPath()` 选预算；`app.send_code_request_timeout`（默认 20s，`0` = 沿用 `request_timeout`）只放宽 send-code，不抬全局。
  `context.WithTimeout` 只能缩短不能延长，所以「在路由上再挂一层更大的 Timeout」是静默无效的——`TestTimeout_NestedLongerBudgetCannotExtend` 钉住这一点。
- **修复 2（配置化 + 启动校验链）**：`smtp.dial_timeout` / `smtp.send_timeout` 进配置（`WithSMTPTimeouts` 落到连接层，`TestSMTPProvider_WithSMTPTimeoutsAppliesToConnection` 防「写了没接线」）；
  `Validate()` 断言 `dial + send < 预算 ≤ write_timeout` 且 `预算 ≥ request_timeout`，不满足直接拒绝启动。未配 `smtp.host` 的部署不受约束，升级不会凭空启动失败。
- **修复 3（清理真的执行）**：`rollbackCodeKeys` 用 `context.WithoutCancel(ctx)` + 独立 2s 预算（保留 ctx 里的请求字段、只摘掉取消信号），三处 `_ =` 全部替换，结果进 `auth_code_cleanup_total{channel,result}` 并打日志。
- **修复 4（Router 预算切分）**：`sender.Router` 顺序尝试多个 Provider 时按「剩余预算 ÷ 剩余尝试数」切分，主通道拖满再也不会让备用通道拿到过期 ctx；上下文已结束则停止空转，并在错误里写明剩余通道未被尝试。
- **未做（有意）**：`dispatch_error` 不退还配额——滚动 24h 窗口按请求计数是刻意设计（防用失败重试刷上限），改为文档化 + 指标告警口径（metrics.md / openapi.yaml）。发码异步化（`status=queued`）留作后续。
- 测试均为反向验证过：把修复改回旧实现后对应用例转红（超时后键残留 `exists=2`、备用通道 `live=false`、send-code 预算读回 100ms）。

---

## 一、总体结论

这是一套**明显高于市面平均水平**的 Go API 脚手架：分层落地扎实，安全细节做过专门打磨，CI 门禁不是摆设。核心骨架可以直接承载真实业务。

**值得保留的强项**

| 维度 | 具体表现 |
|------|----------|
| 分层 | handler 只做绑定/调用/返回；service 编排 repo；repo 接口与 `sqlcgen` 解耦；未发现 handler 直连 SQL |
| 安全 | 可信代理收紧（[router.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/router.go#L31-L41)）、生产 fail-closed（[config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L265-L320)）、canonical UUID 吊销键、refresh 黑名单 TTL 跟随票据寿命、验证码配额/冷却用 Lua 原子化 |
| 契约 | OpenAPI 与路由**双向**比对（[contract.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/openapi/contract.go#L74-L92)），CI 强制生成物 drift 检查 |
| 测试 | 非测试代码 9,032 行 / 测试 10,803 行；单测 + testcontainers 集成 + HTTP E2E 三层，CI 覆盖率门槛 55% |
| 可观测 | 自建 Registry（不污染全局）、路由模板做 label 防基数爆炸、method 收敛为 OTHER |
| 交付 | 多阶段构建 + 非 root + 只读根文件系统、K8s 探针/PDB/preStop/优雅停机对齐、Docker 镜像冒烟 job |

**结构性风险（不是"有 bug"，而是"会随时间腐化"）**

1. **双数据库驱动已经事实上存在，但只有一套治理流程**——文档完全不提 MySQL。
2. **会话/令牌的有效期语义不一致**，刷新路径没有续期，行为与文档描述有偏差。
3. **Service 层直接返回 `*errcode.Error`**，把 HTTP 语义固化进业务层，后续做重试、编排、复用会卡住。

---

## 二、文档约定 vs 实际落实

| `docs/architecture.md` 的约定 | 落实情况 |
|------|------|
| HTTP 层只做绑定/调用/返回，不写 SQL | ✅ 全部 handler 符合，包括 admin/todo |
| Service 依赖 repo 接口，不依赖 `sqlcgen` | ✅ 仅 `repo/pg` 引用 `sqlcgen` |
| Repo 接口 + `pg` 实现 + `sqlc` 生成 | ✅ PG 侧完整；⚠️ MySQL 侧绕开 sqlc 手写 SQL |
| 新增模块六步（migration → sqlc → repo → service → app → http） | ✅ Todo / Admin 两个示例完整走通 |
| 技术栈 PostgreSQL | ❌ 代码/compose/CI 支持 MySQL，README 与全部 docs 零提及 |
| 中间件顺序 | ✅ 与文档一致，且 CORS 先于限流的理由在代码里有落地 |
| `frontend/`、`apps/node`、`apps/python` 子服务 | ❌ 仓库中不存在，文档以"可创建"措辞保留，但容易误导新人 |
| 配置项清单 | ✅ 基本齐全；⚠️ `docs/env-vars.md` 缺 `DB_DRIVER` 与 MySQL 相关说明 |

**判断**：文档承诺的"分层不泄漏"是真实兑现的，这是本仓库最大的资产；漂移集中在**数据库栈**和**目录规划**两处。

---

## 三、问题清单（按严重度）

> P0 = 可直接导致数据/权限事故；P1 = 明确的行为缺陷或运维风险；P2 = 设计债与体验问题。本次**未发现 P0 级漏洞**。

### P1-1 双数据库驱动缺少治理：支持 MySQL，但文档、迁移、SQL 全部半套

- 代码里 `cfg.DBDriver == "mysql"` 分支完整存在（[app.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/app/app.go#L60-L90)），并有 250 行左右的手写 SQL repo（[store.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/repo/mysql/store.go)）与独立的 MySQL 集成测试。
- 迁移只有一份压缩版 [000001](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/mysql/000001_init_schema.up.sql)，把 PG 的 000001/000002/000003/000004 合并进去了。下次加业务表时，**必须同时改两套迁移**，而流程、CI 校验、文档都没有约束这件事。
- `sqlc.yaml` 只声明 `engine: postgresql`（[sqlc.yaml](file:///Users/pxiong/Code/personal/Studiory/backend/sqlc.yaml)），MySQL 侧是第二份手写 SQL，等于**同一查询维护两遍**，且 MySQL 侧 `List`/`Count` 用 `(?='' OR phone LIKE ?)` 这种写法，PG 侧用 sqlc 参数化，两边索引利用方式也不同。
- README 第 1 行写"技术栈固定"，[README.md](file:///Users/pxiong/Code/personal/Studiory/README.md#L21-L31) 只有 PG；但 compose 有 `mysql` profile（[docker-compose.yml](file:///Users/pxiong/Code/personal/Studiory/docker-compose.yml#L74-L127)），Makefile 有 `DB_DRIVER=mysql` 分支（[Makefile](file:///Users/pxiong/Code/personal/Studiory/Makefile#L6-L9)），CI 有 MySQL 集成 job（[ci.yml](file:///Users/pxiong/Code/personal/Studiory/.github/workflows/ci.yml#L120-L122)）。

**影响**：新同学按 README 只会在 PG 上开发；一旦有项目选 MySQL，迁移脚本、索引、时间语义（`DATETIME(6)` vs `TIMESTAMPTZ`）都会靠人肉记忆维护。

**建议（二选一，不要悬空）**

- **方案 A（推荐，除非确有多云/存量 MySQL 需求）**：删除 MySQL 栈。收益：少 1,100 行重复实现、少一套迁移、少一个 CI job，脚手架更"固定"。删除成本低——只涉及 `repo/mysql`、`migrations/mysql`、compose 两个 service、Makefile 分支、CI 一个 job、`config` 的 driver 分支。
- **方案 B**：正式把 MySQL 做成一等公民。要求：
  1. `sqlc.yaml` 增加 `engine: mysql` 的第二组配置，生成 `sqlc/genmysql`；
  2. MySQL 迁移与 PG 一一对应（编号相同、语义相同），CI 增加"两套迁移表结构 diff"检查（可用 `atlas schema diff` 或 `schemadiff`）；
  3. README/docs 增加"选择数据库"章节，明确时间类型、排序规则（collation）、唯一约束的差异；
  4. 新增模块 checklist 加一步"同步两份 migration + 两套 sqlc"。

---

### P1-2 邮箱/手机号未规范化，PG 与 MySQL 行为不一致

注册写入时 `Phone`/`Email` 原样落库（[register.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/register.go#L51-L90)），登录查询做精确匹配（[login.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/login.go#L262-L296)）。但：

- PG 的 `email VARCHAR(255) UNIQUE` 是**大小写敏感**（[000001](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000001_init_schema.up.sql#L5-L14)）；
- MySQL 的 `utf8mb4_unicode_ci` 是**大小写不敏感**（[mysql 000001](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/mysql/000001_init_schema.up.sql#L1-L14)）。

**后果**：PG 上 `A@x.com` 与 `a@x.com` 可注册成两个账号，用户换大小写就登录失败；MySQL 上则报 1062。同类问题还有手机号：`13800138000` 与 `+8613800138000` 视为不同账号。

**修复**：在 HTTP/service 边界统一 canonical 化（email → `strings.ToLower(strings.TrimSpace())`；手机号 → E.164 或纯 11 位），并在 PG 加 `CREATE UNIQUE INDEX ... ON users (lower(email)) WHERE email IS NOT NULL`；`strutil` 里加 `NormalizeEmail` / `NormalizePhone` 单测。当前 `loginAccountID` 已经 lower 了账号用于防爆破计数（[brute_force.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/brute_force.go#L93-L103)），说明"应该统一"这件事已被认可，只是没落到存储层。

**状态**：已修复。归一化原语落在 [strutil.go](file:///Users/pxiong/Code/personal/Studiory/backend/pkg/strutil/strutil.go)（`NormalizeEmail` / `NormalizePhone` / `NormalizeAccount`，均幂等，邮箱不剥 `+tag`、手机号仅在剩余部分匹配 `1[3-9]\d{9}` 时才剥 `0086`/`86`）；`internal/service/auth` 的五个入口统一过它——`SendCode` 与三个验证码键构造函数（[sendcode.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/sendcode.go#L258-L290)）、`loginWithCode` + `findUserByAccount`（[login.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/login.go#L67-L69)）、`loginAccountID`（[brute_force.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/brute_force.go#L95-L108)）、`RegisterInput.Canonicalize` + `checkAccountExists`（[register.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/register.go#L19-L23)）；`cmd/seed` 与 `SendCodeReq.Validate` 同口径。存储层由 [000005_identity_canonical](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000005_identity_canonical.up.sql) 清洗历史行 + `lower(email)` 表达式唯一索引兜底（不引入 `citext`，托管 PG 常拿不到 `CREATE EXTENSION` 权限），MySQL 侧 `utf8mb4_unicode_ci` 本就等价、无需迁移。测试：`strutil_test.go` 三张用例表、`canonical_test.go`（变体共用冷却/配额、大小写不产生重复账号、失败计数同桶触发锁定）、PG/MySQL 集成测试各一条驱动语义对齐断言。

**复核（2026-11-25）**：判定维持“已修复”，且 `UpdateProfile` 不含邮箱/手机号字段，确认无旁路。本批残留的口径问题（send-code 与 register/login 入参宽严不一、phone 历史数据未清洗）见 0.3 的 N-2、N-3。

---

### P1-3 会话有效期与 Refresh Token 有效期语义不一致

- 会话键 TTL 取 refresh TTL（[app.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/app/app.go#L99)）。
- `Refresh` 保持同一 `sid` 并签发新的 refresh token（[token.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/token.go#L50-L104)），但**没有续期 Redis 里的 session 键与 `sessions:uid:*` 集合**。
- 多设备模式下每次 `Register` 都会 `Expire(setKey, sessionTTL)`（[session.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/session/session.go#L69-L76)），这会**顺带延长所有旧 sid 的成员有效性**；而集合成员本身没有独立过期时间。

**可观察到的错误行为**：用户第 6 天刷新拿到"还有 7 天"的新 refresh token，但第 7 天 session 到期 → 刷新被拒，被迫重新登录；反之，过期很久的旧 sid 因为集合被后续登录续期而仍能通过 `Validate`。

**修复方向**：明确一种模型并写进 `docs/session.md`：
- 绝对过期（推荐）：session 写入 `expire_at`，刷新时校验但不延长；文档写明"最长 7 天必须重新登录"；
- 滑动过期：刷新时 `Expire` 续期 session 键与集合，且集合成员按 sid 单独设 TTL（例如 `session:{sid}` 键 + `SADD` 后定期清理，或改用 `ZADD` 存过期时间戳）；
- 顺手把 `Validate` 的"兜底分支"（[session.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/session/session.go#L117-L121)）去掉或注释清楚——它现在让"集合续期"的副作用变成隐式行为。

---

### P1-4 Access Token 默认 2 小时，权限回收完全依赖 Redis 吊销

[base.yaml](file:///Users/pxiong/Code/personal/Studiory/backend/config/base.yaml#L33-L35) 里 `access_ttl: 2h`。这意味着改密/降权/禁用之后，**只要吊销键写入失败或 Redis 短暂不可用（fail-open 开发默认）**，旧 token 最长还能活 2 小时。当前代码已经把"吊销是否成功"透出为 `sessions_revoked`，这是对的；但默认 TTL 偏大放大了这个窗口。

**建议**：access TTL 降到 15–30 分钟（refresh 保持 7–30 天），并在 `Config.Validate()` 增加 `access_ttl < refresh_ttl`、`access_ttl <= 1h`（warn 即可）的校验。README 快速开始里的 curl 流程不受影响。

---

### P1-5 缺少请求级超时与数据库语句超时

- 路由全局中间件里没有 `context.WithTimeout`（[router.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/router.go#L43-L62)）；
- pgx 连接池未设置 `statement_timeout` / `query_timeout`（[postgres.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/store/postgres.go#L20-L46) 只设置了池大小与生命周期）。

`WriteTimeout=30s` 只截断响应，**不会释放**还在执行的 DB 查询；一次慢查询（缺索引、锁等待）就能长期占住连接，`max_conns=20` 很快被打满，表现为全站 503。

**修复**：
1. 加 `middleware.Timeout(5s)`：`c.Request = c.Request.WithContext(ctx)`，超时返回统一 503 信封；
2. DSN 追加 `statement_timeout=3000`（PG）/ `readTimeout,writeTimeout`（MySQL），或在 `NewPostgres` 里用 `AfterConnect` 执行 `SET statement_timeout`；
3. Redis 侧设置 `ReadTimeout/WriteTimeout`（`store.NewRedis` 目前只设了 `PoolSize`）。

---

### P1-6 限流存储失败时静默降级为进程内内存

[rate_limit.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/rate_limit.go#L96-L112)：`limiteredis.NewStoreWithOptions` 失败就 `memory.NewStore()`，**没有任何日志**。多副本部署下每个 Pod 各算一份配额，实际阈值变成 `N × per_minute`，而运维看不到任何异常。

**修复**：降级时 `logger.Error` 并打点（`rate_limit_store_fallback_total`）；生产环境建议直接返回启动错误（fail fast），或显式配置 `rate_limit.allow_memory_fallback: false`。

---

### P2 级问题（设计债 / 体验）

| 编号 | 问题 | 位置 | 建议 |
|------|------|------|------|
| P2-1 | Service 接口返回 `*errcode.Error`，业务层绑定 HTTP 错误码；无法 `errors.Is`、无法携带 cause，且存在 typed-nil 风险（`nil *errcode.Error` 传给 `resp.Fail` 会 panic） | [service.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/service.go#L27-L34)、user/admin service 同理 | 引入 `internal/domainerr`（或直接返回 `error` + sentinel），HTTP 层统一 `errcode.From(err)` 映射；repo 已经用 sentinel（`repo.ErrNotFound`），两套错误模型应统一 |
| P2-2 | service 日志不带 `request_id`，与访问日志无法串联 | [logging.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/logging.go#L9-L24) | `LogSupport` 增加 `WithContext(ctx)` 取 context 里的 logger；`RequestID` 中间件把 `request_id` 注入 context |
| P2-3 | 无分布式追踪 | 全局 | 接 OTel：gin 中间件 + pgx `QueryTracer` + `redis.Hook`，至少打通 trace_id 与日志 |
| P2-4 | 缺少"最后一个 admin"保护与后台审计 | [admin/service.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/admin/service.go#L145-L215) | 降权/禁用前统计 `role=admin AND status=active` 数量；增加 `admin_audit_logs` 表（actor/target/action/before/after/ip） |
| P2-5 | CORS 兜底是死代码；`*` + credentials 未校验；`X-Request-Id` 未暴露 | [cors.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/cors.go#L17-L32) | 删除默认 localhost 兜底（`Validate` 已强制非空）；`ExposeHeaders` 加 `X-Request-Id`；`Validate` 拒绝 `*` 与 `allow_credentials=true` 组合 |
| P2-6 | 配置校验缺 TTL / Redis 超时 / `key_prefix` 约束 | [config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L220-L328) | 补 `access_ttl > 0`、`refresh_ttl > access_ttl`、`redis.key_prefix` 非空且不含 `:` |
| P2-7 | 死代码 `postgresReadyCheck` 仅被测试引用 | [app.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/app/app.go#L218-L225) | 删除，或改用 `pool.Ping` 直接构造 `ReadyCheck` |
| P2-8 | `/ready` 串行检查且共享 2s context，DB 卡住时 Redis 根本没被探测 | [health.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/health.go#L22-L40) | `errgroup.WithContext` 并发 + 每项独立超时；响应体带上每个依赖的结果 |
| P2-9 | 文档漂移：`frontend/`、`apps/node`、`apps/python` 不存在；示例 migration 编号 `000002` 已被占用 | [architecture.md](file:///Users/pxiong/Code/personal/Studiory/docs/architecture.md#L218-L233)、[architecture.md](file:///Users/pxiong/Code/personal/Studiory/docs/architecture.md#L64-L70) | 改成"若需要则创建"的语气并注明当前不存在；示例编号改 `000005_orders` |
| P2-10 | `Deps` 是上帝结构体：每加一个模块要改 5 处（Deps 字段、validateDeps、app 装配、router 挂载、docs） | [deps.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/deps.go)、[router.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/router.go#L89-L118) | 模块化注册：`type Module interface{ Register(*gin.RouterGroup) }`，`app.New` 收集 `[]Module`，`validateDeps` 退化为启动时逐个 `module.Init()` 报错 |
| P2-11 | 每个已鉴权请求 2 次 Redis 往返（revoke + session） | [auth.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/auth.go#L46-L54) | 用 pipeline/MGET 合并；或把 revoke 时间戳缓存 5–10s（接受极小延迟） |
| P2-12 | 后台列表 `keyword LIKE '%x%'` 全表扫描，且 `Page` 很大时 OFFSET 深翻 | [mysql store.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/repo/mysql/store.go#L109-L133) | 明确列表规模上限；若增长，改成前缀匹配 + 游标分页（`created_at,id`） |
| P2-13 | `oauth.wechat.app_secret` 配置存在但代码未使用（当前只校验客户端传入的 access_token） | [config.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L95-L101) | 要么实现 code→token 流程，要么删字段并在文档标注"预留" |

---

## 四、优化方向（按主题，含优先级）

### A. 数据层：先做减法，再谈扩展
- **决策点**：MySQL 留或删（见 P1-1）。这是当前唯一会持续产生双倍维护成本的决策，越早定越好。
- 迁移治理：引入 `squawk`/`atlas lint` 检查破坏性 DDL；给 `migrate down` 加 CI 冒烟（现在有 down 脚本但没人执行过）。
- sqlc 之外再补一层"查询必须有索引"的 review 约定；`todos(user_id, created_at)` 已经做对，可作为范式。

### B. 错误模型：把 HTTP 语义从 service 拿出去
- 新增 `internal/domainerr`：`NotFound/Wrapf/...` + `errors.Is/As`。
- `pkg/errcode` 只保留在 HTTP 边界做映射；`resp.Fail` 增加 `err == nil` 防护。
- 收益：service 可被 gRPC/CLI/worker 复用；日志能保留 cause；测试不再断言错误码常量。

### C. 会话与令牌：把语义写死并测试
- 按 P1-3 选定绝对/滑动模型，用表驱动测试覆盖"登录→刷新→过期→登出"四态。
- Refresh Token Rotation + 复用检测：在 Redis 存 `refresh_jti -> sid`，旧 jti 被二次使用则整条会话家族吊销（现在的单 token 黑名单已能防重放，但无法识别"家族被盗"）。
- 预留 `kid` 支持，为密钥轮换铺路（现在是单一 HS256 secret）。

### D. 可观测性：从"能看"到"能定位"
1. **trace**：OTel + gin + pgx + redis hook，采样率可配；
2. **日志**：service 日志注入 `request_id`/`trace_id`/`user_id`，统一字段名（现在 `user_id` 有了，缺前两个）；
3. **指标**：补 `db_pool_acquired_conns` 告警（collector 已有，缺文档与告警规则）、`auth_login_fail_total{reason}`、`rate_limit_rejected_total`；
4. **告警**：`docs/metrics.md` 增加 3 条起步规则（5xx 比例、P99、ready 失败）。

### E. 性能与稳定性
- 请求超时 + DB statement_timeout（P1-5）优先于任何缓存优化——先保证"慢"不会变成"挂"。
- Docker/compose 给 `api` 加 healthcheck；K8s 补 `seccompProfile: RuntimeDefault`、`automountServiceAccountToken: false`、NetworkPolicy 示例。
- 压测基线：用 `k6` 跑 login/refresh/todo 三条链路，把结果写进 docs，作为后续回归门槛。

### F. 安全加固（在现有良好基础上补口）
1. 邮箱/手机号 canonical 化 + PG `lower(email)` 唯一索引（P1-2）；
2. 管理员"最后一人"保护 + 审计表（P2-4）；
3. **已修复（2026-11-27）** 登录响应时间恒定化：原先"用户不存在"走 `recordLoginFail` 后立即返回，比密码校验分支少一次 bcrypt（实测 cost 10 约 45–100ms），存在**时序侧信道**可用于枚举账号；现在三条失败分支（账号不存在 / 账号无密码 / 密码错误）都经 `verifyPassword` 比较一次，无 hash 的两支用与 `bcryptCost` 同 cost 的 `dummyPasswordHash` 补齐计算量（[login.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/login.go#L35-L67)、[register.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/register.go#L17-L50)、[login_timing_test.go](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/login_timing_test.go)）。
4. **已修复（2026-12-15）** 验证码尝试次数按 `code_key` 维度限制：原先只比较并在成功后删除，失败仅靠账号级 5 次/10 分钟锁定，挡不住「对大量号码各试几次」的撒网式枚举。现在 `verifyCodeLua` 原子累加失败次数，默认 3 次即作废验证码（`auth.code_max_attempts` 配置化，`<=0` 关闭，production 要求 > 0）；`SendCode` 用 `storeCodeLua` 写码时原子重置计数；`docs/redis-keys.md`、`docs/code-sender.md`、`docs/env-vars.md` 与单测同步（错 3 次正确码也失效、成功/下发时清理计数）。

> 第 3 点曾值得单独说明：代码注释里写了"防止通过响应时间枚举账号"，但实际只做了"失败也计数"，没有做等时处理——这是**注释与实现不一致**，属于会误导后续维护者的隐患。现已用 dummy bcrypt 兑现该注释，误导性注释也一并改写。

### G. 工程化
- CI 增加：`go vet` 全量、每包覆盖率报告、`gofumpt`（可选）、`openapi` 客户端生成漂移检查。
- 用 `oapi-codegen` 从 `docs/api/openapi.yaml` 生成请求/响应类型，替换手写 DTO，进一步消除手写 tag 维护（字段级 schema 契约已于 2026-12-15 补齐：请求 DTO 与 requestBody schema 核对属性名/required/enum 集合/类型/长度约束、响应类型与 data schema 递归核对并覆盖全部操作，见 §7.4 工程化项现状；生成 DTO 仍未做）。
- `make new-module NAME=order` 脚手架（**已完成 2026-12-15**）：`scripts/new_module.py` 生成迁移/声明、repo 接口与 bunstore 实现、service、handler、OpenAPI 契约用例、conformance、E2E 并完成全部接线；预检拒绝非法名/保留名/Go 关键字/冲突表名，落盘后跑 gofmt/build/test/vet 自检，端到端行为由 `backend/internal/scaffold` 在临时副本上验证（提交 `616776d` + `afe8724` + `b4da1b0`；CI run `49473257460` 六 job 与 Migrations run `49473257489` 三 job 全绿）。

---

## 五、后续开发建议（路线图）

### 阶段 0：一周内，低风险高收益
1. README + docs 补 MySQL 说明，或直接删除 MySQL 栈（决策先行）。
2. 邮箱/手机号规范化 + PG 唯一索引 migration（`000005`）。
3. `Config.Validate` 补 TTL/Redis/`key_prefix`/CORS `*` 校验。
4. 请求超时中间件 + DSN `statement_timeout` + Redis 读写超时。
5. 限流内存回退加日志/指标；删除 `postgresReadyCheck`、CORS 死分支。
6. **已修复**：修正"防响应时间枚举"的实现——`verifyPassword` 对无 hash 的分支也执行一次 dummy bcrypt（见 F.3），不再只是删注释。

### 阶段 1：2–4 周，语义与可观测性
1. 会话模型定稿（绝对/滑动）+ refresh rotation 家族检测 + 测试矩阵。**重放检测已完成（2026-12-15）**：严格轮换，重放（含并发落败方）吊销整族会话并计入 `auth_refresh_replay_total{result}`；会话为绝对过期（见 `docs/session.md`）。剩余可选：并发刷新的 grace 窗口、更多多设备矩阵用例。
2. access TTL 降到 30 分钟，文档同步。
3. OTel 全链路 + service 日志带 `request_id`。
4. `/ready` 并发检查；K8s 安全上下文补齐。

### 阶段 2：结构性演进
1. `domainerr` 错误模型改造（一次改一个模块，auth → user → admin）。
2. 模块注册机制替换 `Deps` 上帝结构体。
3. `oapi-codegen` 生成 DTO + `make new-module`。
4. 审计表 + 最后一个 admin 保护 + 基础告警规则。

### 新模块 checklist 建议修订（替换 architecture.md 第六节）
1. 决定归属库（PG only 则跳过 MySQL 双写）；
2. migration（含 down + 索引 + 约束）+ 在 `sqlc.yaml` 注册 schema；
3. 查询进 `sqlc/query`，`sqlc generate`，CI drift 通过；
4. `repo` 接口 + `pg` 实现 + `Store` 暴露；
5. `service` 返回 `domainerr`，不返回 `errcode`；
6. handler 只绑定/调用/返回，路由注册到既有分组；
7. OpenAPI 增补路径与 schema（契约测试强制操作集、请求/响应字段与约束）；
8. 至少 1 个 service 单测 + 1 条 repo 集成测试 + 1 条 E2E happy path。

### 何时应该停止扩展这个脚手架
出现以下任一信号，说明单体脚手架已到边界，应拆分：单表超千万行需要分库、需要跨服务事务、需要独立扩缩容的算力模块（`apps/python` 场景）、需要多团队并行开发同一 `Deps`。在此之前，继续单仓分层是成本最低的选择。

---

## 六、快速收益清单（按投入产出排序）

| # | 动作 | 涉及文件 | 预期收益 |
|---|------|----------|----------|
| 1 | 删 MySQL 或补文档+双迁移流程 | README、docs、repo/mysql | 消除最大维护歧义 |
| 2 | email/phone 规范化 + `lower(email)` 唯一索引 | register.go、`000005` migration | 消除重复账号与登录失败 |
| 3 | 请求超时 + statement_timeout | router.go、store/postgres.go | 防止慢查询拖垮全站 |
| 4 | access TTL 30min + 校验规则 | base.yaml、config.go | 缩短权限回收窗口 |
| 5 | 限流回退日志/指标 | rate_limit.go | 让隐性失效可见 |
| 6 | service 日志带 request_id | logging.go、middleware/request_id.go | 排障效率翻倍 |
| 7 | dummy bcrypt 修时序侧信道（**已修复**） | login.go、register.go | 兑现注释承诺 |
| 8 | 删除死代码与 CORS 死分支 | app.go、cors.go | 减少误导 |
| 9 | 文档纠正 frontend/apps 与 migration 编号 | architecture.md | 新人少踩坑 |
| 10 | `make new-module` 脚本（**已完成 2026-12-15**） | Makefile、scripts/new_module.py、internal/scaffold | 把分层约定变成约束 |

---

## 七、全量复核（2026-11-27，HEAD `c287361`）

### 7.1 范围、方法与「已修复」汇总

- **基线**：`c287361`（工作区干净）；范围同首轮：`backend/`、`docs/`、`deploy/`、`docker-compose.yml`、`Makefile`、`.github/`。
- **方法**：静态通读 + 本机 Go 1.26.11 实际执行 `gofmt -l .`、`go build ./...`、`go test ./...`、`golangci-lint run ./...`（0 issues）；远端 CI run `45939432157` 五个 job 全绿，Migrations 因无迁移路径改动未触发。**仍未做**：真实 PG/MySQL 行为对比、压测、生产级时序回归。
- **已在此前批次修掉（不再重复结论）**：P1-2（PG 侧标识规范化 + `lower(email)` 唯一索引）、P1-3（session 绝对过期）、P1-4（access TTL 与校验）、P1-5（请求超时 + PG `statement_timeout`）、P1-6（限流降级可观测）、P2-2、P2-4（最后管理员 + 审计表）、P2-5、P2-6、P2-7、P2-8、P2-9、P2-10、P2-11、N-1~N-4、R-1（发码超时预算链 / Router 预算切分 / mock 不占预算 / 清理脱离取消）、迁移不可变闸门（最早可达基线 + 升级路径测试 + 前置检查接入）、Go 工具链单一来源守卫、登录时序等时化（dummy bcrypt）。
- **结论**：P0 无；P1 两项（MySQL 双驱动、手机号归一化口径漂移）；P2 四项历史遗留中 P2-1 已收口、P2-12 已定界、P2-13 已修复、P2-3 已收口（2026-12-15，见 §7.4），另有六项本轮新增。

### 7.2 P0：无

生产默认值有启动校验（`JWTSecret` 默认值、`AUTH_MOCK_CODE_ENABLED`、按目标/IP 配额、`METRICS_TOKEN`、`SERVER_TRUSTED_PROXIES` 告警，[config.go#L250-L400](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L250-L400)），鉴权链路已合并为单次 MGET，发码预算链有 `Validate` 断言，迁移有不可变闸门与升级路径测试。本轮未发现会导致「凭据泄露 / 数据不可恢复损坏」的阻断项。唯一接近 P0 的是 P1-1 的 MySQL 存量库（该驱动在文档中从未承诺、默认不启用，故按 P1 计；**若决定正式支持 MySQL，应立刻升为 P0**）。

### 7.3 P1（应尽快处理）

#### P1-1 MySQL 双驱动治理：已决策保留并收口（2026-12-03）

**决策记录（2026-12-03，取代首轮「删或留」二选一）**

1. **保留 MySQL**：MySQL 与 PG 同为测试目标，不再讨论删除。治理方式改为「压缩快照起点 + 双引擎行为闸门」。
2. **迁移模型**：`migrations/mysql/000001` 是压缩快照起点；此后变更按 MySQL 自身编号追加，不为 PG `000003`–`000007` 逐号回填。未来 PG 迁移按需补 MySQL 孪生，语义由 `internal/dbparity` 与双引擎行为对比锁定。
3. **范围**：`users`/`auth` 作为脚手架能力保留并文档化；`todos` 是唯一可移除的示例模块。
4. **技术路线**：不引入 GORM；关系型运行时统一走 bun 四步计划（约束 → `users` 纵切 → 逐模块替换 → 删除 sqlc）。ent 仅在 bun 触雷后做有界对比，不并行投入。

**已落地证据**：MySQL 迁移已覆盖手机号/邮箱清洗、`(role,status)` 索引、身份列 collation 与 provider 预检；升级回放测试与 `dbparity` 结构/行为对比已进 CI；`DB_DRIVER` 已进 `docs/env-vars.md`、`backend/.env.example` 与 `docs/deploy.md`。

**剩余治理项**：已全部收口——README 已新增「选择数据库（`DB_DRIVER`）」章节并写明 MySQL 正式支持；MySQL 语句超时由 T3-6 实现并加集成断言；sqlc 与 `repo/pg` 于 T2-6 删除（见 `docs/db-migration-todos.md`）。

#### P1-2 手机号归一化三份口径已收口（2026-12-11）

- **三处实现**：[strutil.NormalizePhone](file:///Users/pxiong/Code/personal/Studiory/backend/pkg/strutil/strutil.go#L80-L104)、[000007 的预检 CTE + 三条 UPDATE](file:///Users/pxiong/Code/personal/Studiory/backend/migrations/000007_identity_canonical_phone.up.sql)、[scripts/check_phone_collisions.sql](file:///Users/pxiong/Code/personal/Studiory/scripts/check_phone_collisions.sql)；第四处是 `scripts/migration_upgrade_test.sh` 的种子与对旧 `000005` 的探测。
- **漂移点（可复现）**：Go 只删固定字符集 `空格 \t - . / ( ) +`；SQL 用 `regexp_replace(phone,'[^0-9]','','g')` 删**所有**非数字。于是 `138_0013_8000`、`138,0013,8000`、含全角字符或换行的号码：Go 保留（随后被 `phone_cn` 拒绝），SQL 清洗成裸号。两份「预检」（000007 内的 DO 块与 scripts 脚本）也是同一段 CTE 的复制品。
- **影响**：运行时入口校验把大部分异常写法挡在门外，短期不会造成线上登录失败；但**迁移结果与运行时口径不一致**。一旦放宽 `phone_cn`、导入外部数据，或只改其中一处，就会出现「清洗成功却查不到人」或「预检放过、UPDATE 撞号」。
- **建议**：把 Go 规则定为唯一黄金口径（或反向统一成 `[^0-9]`），产出一张「输入 → 期望」黄金表，Go 单测与迁移测试共用同一批样例；SQL 侧改成同一字符集；`000007` 预检与 `scripts/check_phone_collisions.sql` 合并为一个 `psql -f` 可直接执行的文件，消灭两份 CTE。

> 与旧的「P1-2 邮箱/手机号未规范化」不是同一件事：PG 侧的规范化与唯一索引已完成，这里剩的是**口径副本之间**的漂移。

**已收口（2026-12-11）**：黄金表三端锁定补齐——email 侧新增 PG 000005 回放与撞号脚本口径（[migration_upgrade_test.sh](scripts/migration_upgrade_test.sh) 5c/5d：每轮新建干净库 `goto 4`（尚未跑 000005 的存量库状态）后写入，5c 再 up 到 HEAD 断言清洗结果，5d 以同一批样例驱动 [check_email_collisions.sql](scripts/check_email_collisions.sql)），phone 侧沿用 5/5b；两份预检 SQL（000007 内嵌 CTE 与 [check_phone_collisions.sql](scripts/check_phone_collisions.sql)）的物理合并因 000007 受迁移不可变闸门约束不可行，改为常驻文本对照 [phone_precheck_parity_test.go](backend/migrations/phone_precheck_parity_test.go)（空白归一化后逐字符比对，无 DB、随默认 `go test ./...` 运行，单侧改动即红；此前该目录被 integration tag 排除、wildcard 静默跳过），行为口径仍由 5/5b 黄金样例锁住。验证：本机 PG16 全脚本九节全过（5c/5d 各 10 条样例，两跑）；CI run `48726291243`（head `9404b3d`）六 job 全绿（backend job 含新 parity 测试），Migrations run `48726292069` drift/upgrade/immutable 全绿——upgrade 42s → 46s（新增 20 轮建库/迁移），仍在 1 分钟内。

### 7.4 P2：历史遗留（行内状态持续更新）

| 编号 | 现状证据 | 影响 | 建议 |
|------|----------|------|------|
| P2-1 **已修复（2026-12-11）** | 按 [ADR 0004](docs/adr/0004-domain-error-migration.md) 全量迁移，一个模块一个提交：todo 试点（`42a3b58` / `0d29676`）、user `3cf59d5`、admin `82322f2`、auth `1728b3f`；收尾删除 `ParseUUID`/`ParseUUIDPair` 的 errcode 变体、启用 depguard `service-no-errcode`。wire（code / msgID / HTTP 状态）由 `internal/http/errors_test.go` 两组映射用例锁定（21 个领域码 + 两个历史文案变体），auth 渠道禁用用例不再在 service 层断言 HTTP 语义 | service 层曾耦合 HTTP 语义与 i18n，错误只能按全局 `errcode` 指针比较 | 已完成：service 只返回 `internal/service/domainerr`，映射集中在 `internal/http/errors.go`；service 层导入 `pkg/errcode` 会被 lint 拒绝 |
| P2-3 **已修复（2026-12-15）** | 按 [ADR 0005](docs/adr/0005-otel-tracing.md) 实施 traces-only：`internal/telemetry` 持有 SDK provider 与适配器（otelgin / redisotel），DB 埋点落在 bun 缝（factory 注入 bunotel QueryHook，PG/MySQL 同覆盖；未按原字面用 pgx QueryTracer，理由见 ADR）；router 链 `RequestID → Tracing → Metrics`；[access_log_fields.go](backend/internal/http/middleware/access_log_fields.go) 与 [logging.go](backend/internal/service/logging.go) 从 ctx span 注入 `trace_id`/`span_id`（未采样也有）；Redis 安全门禁 `WithDBStatement(false)` 且由 miniredis 单测锁定；`tracing.*` 五项配置带启动校验（endpoint 格式在 telemetry 装配时解析失败即启动失败）。提交 `5ced102`（ADR）→ `6f1eb15`（配置）→ `914eb50`（telemetry 与依赖）→ `8d4672a` + `50dc2e6`（装配；后者补齐前一提交遗漏的 telemetry 文件并下沉 bun 埋点到 factory）→ `00fc31e`（文档）→ `a068d7e`（升级 otel v1.47.0 / grpc v1.83.2 修复 govulncheck）→ `0295afe`（复核修复：endpoint 解析器 fail-fast、URL 省略路径补 `/v1/traces`、拒绝 NaN 采样率）→ `00382c7`（文档同步）→ `497df0a`（第二轮复核修复：IPv6 zone `host:port`、生产明文 Warn 覆盖 `http://` URL）→ `0b30a86`（文档同步）；CI run `49455286386`、`49459076356` 与 `49463257026` 六 job 全绿（首个 push `00fc31e` 仅 vuln 失败） | 跨 DB/Redis 的耗时曾只能靠日志时间戳拼，`request_id` 不跨进程 | 已完成：默认关闭零开销，开启后 fail-fast + 5s flush；OTLP 后端不可用只留 Warn（见 ADR 后果） |
| P2-12 **已定界（T4-3，接受现状）** | bunstore 实现不变：`applyUserFilters` 仍是 `%kw%`（PG `ILIKE` / MySQL ci `LIKE`），列表 + `COUNT(*)` 各一次顺序扫描，`LIMIT/OFFSET` 分页。T4-3：`pkg/pagination` 增 `MaxPage=10000` 显式钳制（最深 OFFSET ≈ 百万行，只防跑飞、不解决线性变慢），OpenAPI 两个列表端点的 `page` 补 `maximum: 10000`；`docs/examples/admin-user-management.md` 新增「规模边界与增长路径」——成本模型、EXPLAIN ANALYZE 实测方法与三步增长路径（前缀匹配 + 表达式索引 → `(created_at, id)` keyset → pg_trgm/FULLTEXT） | 前后通配无法走 B-tree，数据量上来列表页变全表扫；深分页线性变慢 | 已按「明确列表规模上限 + 增长路径」收口；搜索/分页结构调整属业务决策，不在脚手架默认路径 |
| P2-13 **已修复（T4-3，删除预留键）** | 选择「从配置与文档移除」而非实现 code→token：配置字段、`oauth.wechat.app_secret` 绑定与 `OAUTH_WECHAT_APP_SECRET` 映射、`base.yaml`/`production.yaml`/`local.yaml.example`/`.env.example`/k8s `secret.example.yaml`、`docs/oauth.md`/`docs/env-vars.md` 全部移除；`docs/oauth.md` 明示 Wechat Provider 仅支持 `access_token + open_id`，接入 code 换 token 需自行实现并新增配置键。`config/envdocs_test.go` 的绑定-文档双向比对随删随绿 | 配置项暗示「已支持 code 换 token」，生产填了也不生效 | 已按「移除该键」收口，无遗留（微信登录实际走 `access_token + open_id` 不变） |

工程化项现状（首轮 G 节，简述）：OpenAPI schema 级契约已补齐（2026-12-15，提交 `cca70b0` + 文档 `88607f9`，CI run `49466432180` 六 job 全绿：请求 DTO 与 requestBody 属性/required/enum/类型/长度约束核对、响应类型与 data schema 递归核对、全部操作覆盖对账与文档结构自检；同步修正 openapi.yaml 中 `UpdateTodoReq.done` 误标必填、`code` 长度、send-code 400 schema 等漂移，health/ready/admin ping/改密响应改用具名结构体、wire 不变）；CI 覆盖率门槛已从 50% 提到 55%（见 N-12）；`make new-module` 脚手架已完成（2026-12-15，提交 `616776d` + `afe8724` + `b4da1b0`，CI run `49473257460` 六 job 与 Migrations run `49473257489` 三 job 全绿：生成迁移/声明、repo/bunstore、service、handler、OpenAPI 用例、conformance、E2E 并自动接线，预检拒绝非法名/保留名/Go 关键字/冲突表名，`backend/internal/scaffold` 在临时副本验证生成成功、非法输入不改仓库与重复生成拒绝）；oapi-codegen 生成 DTO 仍未做。

### 7.5 本轮新增发现（P2）

| 编号 | 问题 | 证据 | 建议 |
|------|------|------|------|
| N-7 **已修复** | `verifyCode` 把 Redis 故障伪装成「验证码错误」 | 已改三态 `(bool, *errcode.Error)`：[sendcode.go#L298-L341](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/sendcode.go#L298-L341) 中 `cache == nil`、`Eval` 失败、Lua 返回值类型异常都返回 `ErrInternal` 并 `LogInternal`（带 `code_type` 与脱敏 target）；[SendCode#L136-L147](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/sendcode.go#L136-L147) 补 nil cache 守卫（记 `storage_error` 指标，此前会 panic） | 登录/注册在 [login.go#L86-L93](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/login.go#L86-L93)、[register.go#L166-L173](file:///Users/pxiong/Code/personal/Studiory/backend/internal/service/auth/register.go#L166-L173) 直接上抛 500，不再记登录失败；测试 `TestVerifyCodeWithoutCacheReturnsInternal` / `TestLoginWithCodeRedisFailureIsInternal` / `TestRegisterRedisFailureIsInternal` / `TestSendCodeWithoutCacheReturnsInternal` |
| N-8 **已修复（N8-1，2026-12-11）** | 审计写入非事务且失败静默 | 已改为同事务 fail-closed：`repo.UserAuditTxRunner`（`WithUserAuditTx` 闭包内 `UpdateRole`/`UpdateStatus` + 审计 `Create`，任一失败整体回滚，管理 PATCH 返回 500）；before/after 在事务内批次锁后读取（顺带修复 service 事务外预读竞态）；`invalid_actor` 开事务前拒绝、不写 NULL-operator 行；指标/日志/Redis 吊销移出闭包（MySQL 1213 整事务重试前提）；`admin_audit_write_failed_total` 语义更新：`create_failed`=变更已回滚、`invalid_actor`=操作被拒绝。方案见 `docs/adr/0003-n8-audit-same-tx.md` | 验证：双引擎 conformance（提交可见性 / 外键违例回滚且不误映射 / 交叉管理并发冒烟），单测覆盖回滚、指标恰记一次（含模拟 1213 重试成功）、404/last-admin 不记指标、审计失败错误链保留；本机 PG16 全量 conformance 34/34，CI run 48723270790 六 job 全绿；待办 N8-1 已勾选 |
| N-9 **已修复** | 登录/注册缺专用限流 | 已新增 `middleware.AuthRateLimit`（scope=auth，独立键空间，登录与注册共用额度）：[rate_limit.go#L92-L105](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/middleware/rate_limit.go#L92-L105)、[module.go#L32-L53](file:///Users/pxiong/Code/personal/Studiory/backend/internal/http/module.go#L32-L53)（缺中间件直接报错）。额度 `rate_limit.auth_per_minute` 默认 20，见 [config.go#L252-L264](file:///Users/pxiong/Code/personal/Studiory/backend/internal/config/config.go#L252-L264)、`base.yaml`/`production.yaml`；`RATE_LIMIT_AUTH_PER_MINUTE` 已进 `env-vars.md`/`.env.example`/k8s 清单 | 测试：`TestAuthRateLimit_StricterAndSeparateBucket`（共用桶、换 IP 重算、不写 ip 桶键）、`TestAuthModule_AppliesAuthRateLimit`（缺失报错、send-code 不占桶）、`TestLoad_AuthRateLimitEnvBinding`。账号哈希滑动窗口仍未做（本轮未纳入） |
| N-10 **已修复** | bcrypt 成本固定 10 且无登录时 rehash | 目标 cost 提到 12 并集中为 `auth.PasswordHashCost`（[types.go#L33-L47](file:///Users/pxiong/Code/personal/Studiory/backend/internal/auth/types.go#L33-L47)）；登录成功后 `bcrypt.Cost(hash) < 目标` 才重新生成，经新增 CAS 查询 `UpdateUserPasswordIfUnchanged` 写库（[users.sql#L31-L38](file:///Users/pxiong/Code/personal/Studiory/backend/internal/repo/sqlc/query/users.sql#L31-L38)），失败只记日志 | 测试：`TestLoginUpgradesLowCostHash`、`TestLoginSkipsUpgradeWhenCostIsCurrent`、`TestLoginSurvivesUpgradeFailure`、`TestUpgradePasswordHashSkipsWhenHashChanged`（并发改密不被回写）。注：改密与注册同样用 12，避免降级抖动 |
| N-11 **显式绑定项已与文档比对一致** | 配置项与文档无自动比对 | 实例：`DB_DRIVER` 曾长期未进 `env-vars.md`/`.env.example`；上一批三个 SMTP/发码超时键靠人工同步 | 已加测试：`config/envdocs_test.go` 对 `envBindings` + 非测试代码内 `os.Getenv`/`envOr` 字面量 与 `docs/env-vars.md`（只认表格首列）、`backend/.env.example`（仅 API 配置项）做双向集合比对，漏写与过期均失败。AutomaticEnv 派生别名（如 `DATABASE_PASSWORD`）存在且优先于显式绑定，但不在契约内，已在 env-vars.md 注明 |
| N-12 **已修复** | 覆盖率门槛偏低 | 门槛 50% → 55%（[ci.yml#L176-L184](file:///Users/pxiong/Code/personal/Studiory/.github/workflows/ci.yml#L176-L184)）：按 CI 同款命令（`-race -covermode=atomic ./...`）实测 62.4%，且本机集成/e2e 会 skip，属保守下界；留约 7 个点余量避免轻微改动即红 | 暂不拆模块基线（关键包与整体水位接近，拆分会增加维护成本） |

### 7.6 建议处理顺序

1. **P1-1 已决策**（保留 MySQL，压缩快照模型 + bun 四步计划）；下一步落地第 1 步「约束与组合根」，再进 `users` 纵切。
2. **P1-2 口径黄金表已收口（2026-12-11）**：三端共用黄金表（Go/PG/MySQL，email 侧补 PG 回放 5c/5d）；预检脚本与 000007 因迁移不可变改为常驻文本对照（`backend/migrations/phone_precheck_parity_test.go`），CI run `48726291243` 六 job 全绿。
3. **N-7 已完成**（故障语义与可观测性，改动局部）。
4. **N-8 已完成**：T4-3 过渡指标 + ADR 0003（2026-12-10）方案均已落地；同事务 fail-closed 本体于 N8-1（2026-12-11）实施并经双引擎验证（CI run 48723270790），CODE_REVIEW 转「已修复」。
5. **P2-1 错误模型已收口（2026-12-11）**：todo/user/admin/auth 全部迁移到 `internal/service/domainerr`（wire 不变，映射用例锁定），uuid 的 errcode 变体已删，depguard 固化「service 层不得导入 `pkg/errcode`」；**P2-3 OTel 已实施完成（2026-12-15）**（[ADR 0005](file:///Users/pxiong/Code/personal/Studiory/docs/adr/0005-otel-tracing.md)：traces-only，otelgin + bunotel 单缝覆盖 PG/MySQL + redisotel 关闭命令记录，日志注入 trace_id/span_id；提交 `5ced102..a068d7e`，复核修复 `0295afe`、`00382c7`、`497df0a`、`0b30a86`，CI run `49455286386` / `49459076356` / `49463257026` 六 job 全绿）；**P2-12 分页已定界**（T4-3：规模边界与增长路径进 admin 示例文档，代码保持示例定位，规模化改造属业务决策）。
6. N-11 显式绑定项已与文档比对一致：覆盖 `envBindings` 与代码内直接读取的字面量；AutomaticEnv 派生别名不在契约内（文档已注明）。N-9 / N-10 / N-12 此前已完成。**OpenAPI schema 级契约亦已补齐（2026-12-15）**：请求/响应 schema 与 Go 类型双向核对、全部操作覆盖，提交 `cca70b0`/`88607f9`，CI run `49466432180` 六 job 全绿（见 §7.4 工程化项现状）。

> 本节记录处置顺序与完成状态；实施细节见各条目、ADR 与对应提交。

---

## 附：本次未能验证的部分
- 未执行编译、单测、race、lint、govulncheck、集成/E2E（环境无 `go` 命令）。若需要，可在安装 Go 1.26 后执行 `make cover`、`make lint`、`make test-integration` 复核。
- 未做运行时压测与真实 PG/MySQL 行为对比；P1-2 的 MySQL 大小写行为基于 DDL 排序规则推断，建议用一条集成测试固化（`insert a@x.com` 后 `get A@x.com`）。
  - 现状注记（2026-12-15）：MySQL 身份大小写已由共享 conformance [users.go](backend/internal/repo/conformance/users.go) 的 `testUserEmailCaseInsensitiveUnique`（小写写入后大写重复创建返回 `ErrAlreadyExists`、大写查询命中）与 [engine_details_test.go](backend/internal/repo/conformance/mysqlharness/engine_details_test.go) 的 `TestIdentityCaseSensitivity`（`open_id`/`provider`/`password_hash` 区分大小写）固化；运行时压测仍未做。
