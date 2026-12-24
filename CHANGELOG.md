# 变更记录

面向使用脚手架的开发者和部署人员，记录需要关注的行为变化与升级步骤。首次整理以 `migrations-baseline-20261126` 之后的主要变更为范围；该标签只标记数据库迁移基线，不是应用发布版本。

## 未发布（Unreleased）

暂无新增变更。

## v1.0.0 - 2026-12-24

首个正式版本。参见[发行说明](docs/releases/v1.0.0.md)和[候选版本验收记录](docs/final-04-review.md)。迁移快照为 `migrations-baseline-20261224`；保留 `migrations-baseline-20261126` 用于历史升级回放。

### 升级前必读

1. **先迁移数据库，再部署 API。** PostgreSQL 和 MySQL 维护独立的版本序列。存量库先按[迁移前置检查](docs/deploy.md#阻塞性迁移的前置检查)处理手机号、邮箱归一化冲突，再运行对应的迁移。会话吊销补偿依赖 [PostgreSQL 000009](backend/migrations/000009_pending_session_revocations.up.sql) 或 [MySQL 000006](backend/migrations/mysql/000006_pending_session_revocations.up.sql) 创建的表。
2. **核对生产配置。** 密码注册要求验证码；生产环境默认在 Redis 限流存储初始化失败时终止启动。请检查 [生产环境必改清单](docs/env-vars.md#生产环境必改清单)，并确认验证码渠道已配置。
3. **切换 JWT 密钥前先部署验签配置。** 从单密钥首次轮换时保留 `default`，所有副本加载新旧密钥后再切换签发。`JWT_SECRET` 在密钥环模式下只兼容无 `kid` 历史令牌，详见 [JWT 滚动轮换](docs/env-vars.md#jwt-滚动轮换)。
4. **Kubernetes 发布流程有变。** SQL 不再挂载到迁移 ConfigMap。用同一提交构建 API 和迁移镜像，每次发布创建独立 Job，成功后才更新 API。旧 Secret 中的非敏感开关应迁到 ConfigMap，见[部署手册](docs/deploy.md#迁移与发布约束)。
5. **同步自定义实现。** `UserRepo.UpdateProfile` 以指针区分省略与清空；新增仓储、服务和补偿观察者方法见[升级清单](docs/releases/v1.0.0.md#升级清单)。已生成模块不会被自动改写。

### 新增

- Todo 与新生成模块增加[游标列表](docs/examples/todo-module.md#游标分页)（`/cursor?limit=20`），原页码接口及后台游标格式不变。先应用 PostgreSQL `000011` 或 MySQL `000008` 替换 Todo 复合索引。自定义 `TodoRepo` 和 Todo Service 分别需实现 `ListByUserIDCursor`、`ListByCursor`。已有业务模块不会自动改写。
- 后台新增 [GET /api/v1/admin/users/cursor](docs/examples/admin-user-management.md#游标分页与分批导出)，按 `(created_at, id)` 续读，不查总数。页码接口不变。升级时先应用 PostgreSQL `000010` 或 MySQL `000007` 复合索引迁移，评估大表建索引开销。自定义后台服务需实现 `ListUsersByCursor`，自定义用户仓储需支持 `ListUsersParams.After`。
- 新增 `POST /api/v1/auth/reset-password`，支持通过手机或邮箱验证码重置密码。改密及重置成功时，`sessions_revoked=false` 表示旧会话吊销待补偿，不需要再次提交密码。见 [API 契约](docs/api/openapi.yaml)。
- 增加 [OpenTelemetry 追踪](docs/tracing.md)，可关联 HTTP、数据库、Redis 和 OAuth 外呼；默认关闭。
- 新增 `make new-module NAME=order` 生成业务模块、迁移、契约与测试，见[新增业务模块](docs/architecture.md#新增业务模块标准步骤)。

### 行为变化与修复

- 模块生成改用 [Go 和 OpenAPI 独立标记](docs/architecture.md#新增业务模块标准步骤)，不再按 Todo、Admin 或 Audit 的实现文本定位。旧副本需一并升级标记、分页契约辅助函数和仓储方法集测试。
- `session_revocation_pending` 改为含退避的总积压；原有按批次统计的查询请改用 `session_revocation_batch_size`，另增到期数和快照时间。自定义 `PendingRevocationRepo` 需实现 `Counts`。见[补偿指标说明](docs/metrics.md#会话吊销补偿revocation)。
- Redis 读写和 TLS 握手遵守请求截止时间，连接不回包时 `/ready` 仍按 2 秒预算报告 503。
- HTTP 停机排空窗口改为 `max(10s, SERVER_WRITE_TIMEOUT)`（默认 30s）；超时会强制断开剩余连接并报告失败。升级部署时同步调整[停机宽限期](docs/deploy.md#优雅下线prestop--terminationgraceperiodseconds)（K8s 50s、Compose 45s）。
- PostgreSQL 和 MySQL 统一使用 bun 仓储，移除旧 sqlc 和手写 MySQL 实现。双引擎分别执行迁移回放与结构漂移检查，见[数据库支持范围](README.md#选择数据库db_driver)。
- 管理员角色和状态变更与审计记录同事务提交；改密、重置密码及权限变更在数据库中登记吊销任务。Redis 写入失败后可重试，重启时会扫描待办，且不会误删变更后的新会话。见[吊销补偿设计](docs/adr/0006-session-revocation-outbox.md)。
- Refresh Token 严格单次使用。客户端应串行刷新，并发重复使用同一令牌会吊销该会话。验证码默认连续输错 3 次后失效。见[会话说明](docs/session.md)和[验证码说明](docs/code-sender.md)。
- 公开路由、用户路由和敏感认证路由分别挂载限流器，新增鉴权路由无需修改路径前缀列表。
- 用户资料及 Todo 的 PATCH 只更新显式提交的字段。并发修改昵称和头像不再相互覆盖；自定义 `UserRepo.UpdateProfile` 实现需将昵称和头像参数改为 `*string`，`nil` 表示省略。头像可用空字符串清空，非空时只接受带主机名的 HTTPS 地址。
- 后台用户、Todo 和新生成模块的列表统一按 `created_at DESC, id DESC` 排序，避免静态数据因创建时间相同而跨页重复或遗漏。原页码分页参数不变；翻页期间增删记录仍可能使 OFFSET 偏移。
- [OAuth](docs/oauth.md) 外呼错误和追踪信息脱敏；Apple 登录校验受众及过期时间，区分 JWKS 上游故障与无效令牌，并对刷新失败进行指数退避。移除未使用的 `OAUTH_WECHAT_APP_SECRET`。
- [Seed 初始管理员](docs/deploy.md#初始化管理员)使用与注册一致的密码规则和 bcrypt 成本，重复执行不覆盖已有管理员密码。

### 测试与维护

- OpenAPI 契约版本更新为 `1.0.0`，路由仍使用 `/api/v1`。API 与迁移镜像均支持 OCI 版本、提交号标签；发布构建需传入 `VERSION` 与 `COMMIT`。
- 修复移除 Todo 但尚未新增业务模块时的测试辅助声明未使用告警和历史文档断链。`make scaffold-smoke` 增加构建信息和生成模块的游标续读断言。取消跟踪本机 IDE 项目配置。
- 新增 `bunstore` 双方言无容器单测，覆盖 PATCH、搜索转义、游标边界、吊销补偿和错误映射。`make cover` 与 CI 共用[覆盖率检查](docs/architecture.md#工程化命令)，整体下限从 55% 提到 70%，另对 8 个核心包独立设限。
- CI 新增独立的 ShellCheck 与 actionlint 任务，对每次 push 和 PR 检查脚本、工作流及内联 shell。
- `make rename` 改用 Go 解析器定位 import，不再误改以 `backend/` 开头的磁盘路径、注释和普通字符串。分层测试按当前包路径检查依赖。
- 迁移不可变检查覆盖每个可达的发布标签，PR 和默认分支推送还检查已合入但未打标签的 SQL。旧库升级回放仍从最早可达基线开始。见[迁移不可变闸门](docs/deploy.md#迁移不可变闸门github-侧)。
- 新增 `make scaffold-smoke`，在临时副本验收新项目改名、初始化、注册登录及生成模块后的迁移与 CRUD。修复改名遗漏迁移包和 lint 规则、`order` 示例与自测同名的问题。`make setup` 改为等待 Compose 健康检查通过后再迁移。
- 增加 [kind 部署验收](docs/deploy.md#kind-部署验收)及 [k6 性能基线](docs/performance.md)。正式部署与临时集群共用 `scripts/k8s-release.sh`，仅在本次迁移成功后更新 API。
- 双数据库 E2E 增加多副本吊销补偿、JWT 滚动轮换、Seed CLI 和 Unix 下的 SIGTERM 优雅停机验收。
- 新增 `make docs-check`，在 CI 中离线检查 Markdown 仓库内链接、标题锚点、源码行号和本机路径。
- 新增[从零启动手册](docs/getting-started.md)：干净机器上的工具准备、纯手动起 PostgreSQL/Redis、脚本与 Docker 全栈三条路径、验收清单与排错表。历史选型与迁移文档移入 `docs/archive/` 并标注状态，README 文档索引同步分层（现行 / 归档）。
