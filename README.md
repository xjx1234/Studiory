# Go API 脚手架

一套可复用的 Go 后端 API 脚手架，提供认证、用户管理和可移除的 Todo 示例，支持 PostgreSQL 与 MySQL。用 `make new-module NAME=order` 生成新模块及对应的迁移、API 契约与测试。

**[Studiory v1.0.0](https://github.com/xjx1234/Studiory/releases/tag/v1.0.0)** · [发行说明与升级清单](docs/releases/v1.0.0.md) · [从零启动](docs/getting-started.md)

升级已有项目时，先查看[变更记录与升级提示](CHANGELOG.md)。

## 顶层结构

```text
.
├── backend/          # Golang 后端（统一 API，独立部署）
│   ├── config/       # 分层 YAML 配置
│   ├── migrations/   # PostgreSQL 迁移，mysql/ 子目录存放 MySQL 迁移
│   ├── internal/     # 业务实现（分层见 docs/architecture.md）
│   ├── pkg/          # 可复用公共库
│   └── main.go
├── docs/             # 架构说明、Redis 键规范、部署、示例 API 等
├── deploy/k8s/       # Kubernetes 示例清单（Deployment、Service、ConfigMap、Ingress、PDB、ServiceMonitor、迁移 Job）
├── CHANGELOG.md      # 未发布改动与版本记录
├── docker-compose.yml
└── Makefile
```

## 后端分层（概要）

| 层 | 目录 | 职责 |
|----|------|------|
| 入口 | `main.go` | 日志、配置、信号、启停 |
| 装配 | `internal/app` | 连接数据库（按 `DB_DRIVER`）与 Redis，注入 Service，挂路由 |
| HTTP | `internal/http` | 路由、中间件、Handler（薄层） |
| 业务 | `internal/service/*` | 用例逻辑，编排 repo |
| 数据 | `internal/repo` | 接口 + `bunstore`（bun，PG/MySQL 方言策略）实现 |
| 基础设施 | `internal/auth`、`internal/store`、`pkg/*` | JWT、连接池、统一响应等 |

**开箱即用能力**：健康检查、就绪检查、注册/登录/验证码/刷新/登出、用户资料、角色权限中间件。

**示例模块**：
- Todo CRUD（`/api/v1/user/todos`），演示完整分层，见 [docs/examples/todo-module.md](docs/examples/todo-module.md)。
- Admin 用户管理（`/api/v1/admin/users`），演示 RBAC 后台管理与禁用即时吊销，见 [docs/examples/admin-user-management.md](docs/examples/admin-user-management.md)。

详细约定与「如何加一个新模块」见 [docs/architecture.md](docs/architecture.md)。

## 前置条件

| 工具 | 版本 | 用途 | 安装 |
|------|------|------|------|
| Go | 1.26+ | 编译/测试 | [go.dev/dl](https://go.dev/dl/) |
| Docker | 20.10+，含 Compose v2（支持 `up --wait`） | 起 PG/Redis、全栈体验 | [docker.com](https://www.docker.com/) |
| Python | 3.9+ | `make new-module`、`make test`、文档检查 | 使用 `python3` |
| golang-migrate | 4.17+ | 数据库迁移 | `go install -tags 'postgres mysql' github.com/golang-migrate/migrate/v4/cmd/migrate@v4.17.0` |
| golangci-lint | 2.15+ | 代码检查 | `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest` |

> 在仓库根目录运行以下命令，需要 Make 和 Bash。`make up` 不需要本机 Go/migrate；`make setup` 需要 Docker Compose 和 migrate，`make run` 需要 Go。使用已有 PostgreSQL 和 Redis 可跳过 Docker。
> Go 版本说明：`golang.org/x/net ≥ v0.60.0`（HTTP/2 漏洞修复版）要求 go.mod 声明 `go 1.26.0`，
> 精确补丁版本由 `backend/go.mod` 的 `toolchain` 行钉扎并与 CI 对齐（以该行为准）；golangci-lint 也必须是随 go1.26 构建的 2.15+，
> 旧版会直接拒绝分析 1.26 模块。
> 若本机 Go 低于 1.26 且 `go env GOSUMDB` 为 `off`，自动下载工具链会报
> `checksum database disabled by GOSUMDB=off`，执行一次 `go env -w GOSUMDB=sum.golang.org`
> （或升级到 Go 1.26+）即可恢复。

## 快速开始

从一台干净机器开始的完整流程（工具安装、纯手动起 PostgreSQL/Redis、Docker 全栈、MySQL 变体、验收清单与排错）
见[从零启动手册](docs/getting-started.md)。下面是三条最短路径：

复制为新项目时，先在副本根目录运行 `make rename MODULE=github.com/acme/myapp`（替换成自己的 Go module 路径）。仅体验脚手架可跳过改名。

### 方式一：Docker 一键全栈（推荐快速体验）

构建并启动 API + PostgreSQL + Redis，启动前自动执行数据库迁移：

```bash
make up                              # 全栈启动（含自动迁移）
curl http://localhost:8080/health    # 验证
make logs                            # 查看 API 日志
make down                            # 停止
```

### 方式二：本地开发（推荐日常编码）

仅用 Docker 起依赖，API 在本地用 Go 运行：

```bash
# 一键初始化（复制 .env + 起依赖 + 迁移）
make setup

# 启动后端
make run
```

或手动分步执行：

```bash
# 1. 初始化 backend/.env（已有文件不会被覆盖）
make init-env
# 编辑 DATABASE_URL、REDIS_URL、JWT_SECRET

# 2. 启动并等待 PostgreSQL + Redis 就绪（已有依赖则跳过）
make compose-up

# 3. 数据库迁移（需本地安装 golang-migrate CLI）
make migrate-up

# 4. 启动后端
make run
```

`make migrate-up` 不读取 `backend/.env`。默认连接 Compose 的本地开发库；自备 PostgreSQL 时，请把同一连接串写到 `backend/.env` 的 `DATABASE_URL`，并在迁移时显式传入 `make migrate-up MIGRATE_DATABASE_URL="$DATABASE_URL"`（先在终端设置该变量）。MySQL 的应用和迁移连接串格式不同，见 [MySQL 部署](docs/deploy.md#mysql-部署db_drivermysql)。完全不用 Docker 的手动路径见[从零启动手册](docs/getting-started.md)。

### 首次启动验证

另开终端执行。新库必须先注册，验证码登录不会自动创建账号。以下示例仅供本机开发；相同号码已经按示例注册过时，直接从第 4 步登录。

```bash
# 1. 健康检查
curl http://localhost:8080/health
# {"code":0,"message":"ok","data":{"status":"ok","service":"api","version":"unknown","commit":"unknown","build_time":"unknown"}}
# 三个构建信息由 -ldflags 注入，未注入时均为 unknown（本地开发正常）
curl http://localhost:8080/ready

# 2. 请求验证码（开发环境默认使用固定码 123456）
curl -X POST http://localhost:8080/api/v1/auth/send-code \
  -H "Content-Type: application/json" \
  -d '{"type":"sms","target":"13800138000"}'

# 3. 用验证码注册，设置本地测试密码
curl -X POST http://localhost:8080/api/v1/auth/register \
  -H "Content-Type: application/json" \
  -d '{"grant_type":"password","phone":"13800138000","code":"123456","password":"DemoPass123"}'

# 4. 密码登录
curl -X POST http://localhost:8080/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"grant_type":"password","phone":"13800138000","password":"DemoPass123"}'

# 5. 将登录响应中的 data.tokens.access_token 替换到下方
curl http://localhost:8080/api/v1/user/profile \
  -H "Authorization: Bearer <access_token>"
```

完整启动/部署说明（含生产配置校验、独立迁移）见 [docs/deploy.md](docs/deploy.md)。

开发环境默认启用固定验证码 `123456`（`AUTH_MOCK_CODE_ENABLED=true`）。生产环境会禁止启用该开关，并要求替换默认 `JWT_SECRET`。

常用命令：

```bash
make test        # go test ./...
make cover       # -race 单测及覆盖率检查（整体 ≥70%，另查 8 个核心包，无需 Docker）
make docs-check  # 离线检查 Markdown 链接、锚点和本机路径（Git + Python 3.9+）
make test-e2e    # HTTP、吊销补偿与进程验收（需 Docker：PostgreSQL + Redis）
E2E_DB_DRIVER=mysql make test-e2e  # 同一套用例切换到 MySQL + Redis
make kind-smoke     # 临时 kind 集群：迁移、双副本滚动发布、失败阻断及网络隔离
make perf-baseline  # k6 本机隔离压测：临时 PostgreSQL + Redis，见下方运行条件
make build       # 本地构建（版本默认为 dev），正式构建显式传 VERSION 和 COMMIT
make migrate-up  # 执行迁移
```

E2E 套件包含[多副本吊销补偿](docs/adr/0006-session-revocation-outbox.md)、[JWT 滚动轮换](docs/env-vars.md#jwt-滚动轮换)、Seed CLI 和 Unix 下的 SIGTERM 在途登录验收。运行时会构建临时二进制并启动隔离的测试服务，不需要先运行 `make up`。

[kind 部署验收](docs/deploy.md#kind-部署验收)和 [k6 性能基线](docs/performance.md)使用独立的 [Acceptance 工作流](.github/workflows/acceptance.yml)，也可在 GitHub Actions 手动运行。前者需要 Docker，后者需要本机 PostgreSQL、Redis 和 k6 工具，均不复用现有服务。

## 数据库与 Redis

### 选择数据库（`DB_DRIVER`）

`DB_DRIVER=postgres`（默认）或 `mysql`，由 `internal/repo/factory` 装配。两种引擎共用同一份生产代码路径（`internal/repo/bunstore`，bun 查询构建器 + `Dialect` 方言策略接缝），没有运行时双实现。MySQL 已正式支持（以 8.4 为准；CI 只覆盖 8.4，MySQL 8.0/MariaDB 未经 CI 验证）：共享 conformance（Users/OAuth/Todos/Audit）、app 启动链与 HTTP e2e 在 CI 双引擎运行，语句超时映射与断言齐备——证据见[迁移记录（已归档）](docs/archive/db-migration-todos.md)，DSN/迁移/账号权限见 [docs/deploy.md](docs/deploy.md)「MySQL 部署」。

能力矩阵：

| 等级 | 范围 | 说明 |
|------|------|------|
| 实测支持 | PostgreSQL 16、MySQL 8.4 | CI 双引擎跑共享 conformance、app/e2e、迁移回放与声明式 schema 漂移检查 |
| 协议兼容 | Redis 协议（Valkey/KeyDB 等，经 `REDIS_URL`） | 业务只依赖 Redis 协议语义（Lua 校验、SetNX、MGet），见 [docs/redis-keys.md](docs/redis-keys.md) |
| 明确不支持 | MongoDB、嵌入式 KV、其余 SQL 方言（MSSQL/SQLite/Oracle） | `Dialect` 接口层面可扩展，但未经实现与验证；新增方言按 [docs/add-dialect.md](docs/add-dialect.md) 走完门禁才能写「支持」 |

MySQL 已知限制：

- **超时的语义是「结果未知」，不是「已回滚」**：请求级 ctx 取消只会让驱动断开客户端连接，被取消的 DML 仍可能提交（PG 由服务端 `statement_timeout` 中止语句）。服务层**不得**编写「请求超时即 DB 已回滚」的假设逻辑，需要撤销时必须显式补偿。实测边界见 [docs/env-vars.md](docs/env-vars.md) `DB_STATEMENT_TIMEOUT`。
- **唯一性/collation 口径**：`utf8mb4_unicode_ci` 为 accent-insensitive、`utf8mb4_bin` 列为 PAD SPACE，与 PG `lower()` 语义不同，详见 [docs/db-raw-sql-ledger.md](docs/db-raw-sql-ledger.md) 方言相关节。

### 数据表与 Redis

- **数据表**：`users`、`user_oauth`，以及示例表 `todos`（两引擎结构对齐，类型/排序规则按引擎适配——如 UUID ↔ `CHAR(36)`、时间精度与 collation 差异；迁移分别在 `backend/migrations/` 与 `backend/migrations/mysql/`，新业务表通过新 migration 添加）。
- **Redis**：验证码、Refresh Token 黑名单等，键前缀由 `REDIS_KEY_PREFIX` 控制，见 [docs/redis-keys.md](docs/redis-keys.md)。

## 健康检查与权限

- `GET /health`：进程存活检查，不访问外部依赖。
- `GET /ready`：检查数据库（按 `DB_DRIVER`）与 Redis，可用于容器 readiness。
- `GET /api/v1/admin/ping`：admin 权限示例，需 JWT 且 `role=admin`。

## 常用业务 API

- `GET /api/v1/admin/users/cursor`：管理员[游标分页与分批导出](docs/examples/admin-user-management.md#游标分页与分批导出)，原页码接口继续保留
- `GET /api/v1/user/profile`：获取当前登录用户资料
- `PATCH /api/v1/user/profile`：更新当前登录用户资料（PATCH 语义：省略字段保留原值，显式空串用于清空）
- `GET /api/v1/user/todos?page=&page_size=`：待办页码列表，支持跳页并返回总数
- `GET /api/v1/user/todos/cursor?limit=20`：[待办游标分页](docs/examples/todo-module.md#游标分页)，适合滚动加载；`make new-module` 也会生成这两种接口
- `PATCH /api/v1/user/todos/:id`：部分更新待办（只改请求体中出现的字段，`done` 可显式置 `false`）
- `POST /api/v1/auth/login`（`grant_type=oauth`）：第三方登录，见 [docs/oauth.md](docs/oauth.md)
- `POST /api/v1/auth/reset-password`：凭一次性验证码重置密码（密码与吊销任务同事务提交，返回 `sessions_revoked` 表示吊销是否已完成）

## 示例文档

`docs/examples/` 存放脚手架自带示例模块的说明（如 Todo CRUD）。

- [从零启动手册](docs/getting-started.md)：干净机器上的完整启动路径（手动 / 脚本 / Docker）与排错表
- 示例模块：[docs/examples/todo-module.md](docs/examples/todo-module.md)、[docs/examples/admin-user-management.md](docs/examples/admin-user-management.md)
- OAuth 登录：[docs/oauth.md](docs/oauth.md)
- 多/单设备 Session：[docs/session.md](docs/session.md)
- 验证码下发：[docs/code-sender.md](docs/code-sender.md)
- 结构化日志：[docs/logging.md](docs/logging.md)
- 指标：[docs/metrics.md](docs/metrics.md)
- 分布式追踪：[docs/tracing.md](docs/tracing.md)
- OpenAPI：`docs/api/openapi.yaml`（CI 会校验文档合法性、路由操作集与字段级 schema 契约，见 `make openapi-check`）
- 错误码：`docs/api/errcode.md`
- 环境变量参考：[docs/env-vars.md](docs/env-vars.md)
- 新增 SQL 方言：[docs/add-dialect.md](docs/add-dialect.md)

### 归档文档与复核记录

以下文档保留评审、迁移与选型过程，**不代表现行开发规范**，引用前先对照现行文档：

- [候选版本复核（FINAL-04）](docs/final-04-review.md)：发布准备、双库新项目验收与候选提交的远端检查。
- [发布前质量复核（FINAL-03）](docs/final-03-review.md)：`d997f51` 最终评分 94/100（初评 86），8 项验收通过；含发布前核对清单与初评复现记录。
- [历史代码评审](docs/archive/CODE_REVIEW.md)：2026-11 的评审依据与处理结论，不作为当前待办。
- [迁移记录](docs/archive/db-migration-todos.md)：PG/MySQL 双引擎迁移的完成记录、门禁与 CI 证据。
- [数据访问层选型调研](docs/archive/db-abstraction-research.md)、[选型短评](docs/archive/db-layer-selection-brief.md)、[多数据库支持方案](docs/archive/db-strategy-proposal.md)：选型与方案讨论的历史快照。

## 新项目 checklist

1. 从默认 `backend` 模块首次改名：`make rename MODULE=github.com/acme/myapp`。同步 Go import、构建参数和 lint 规则，并检查 integration 测试依赖。目录名仍为 `backend`。
2. `make init-env` 后在 `backend/.env` 设置开发库、Redis 和 JWT 密钥；共享的非敏感默认值在 `backend/config/base.yaml`。
3. 改 `REDIS_KEY_PREFIX`、`CORS_ALLOW_ORIGINS`，避免多项目互相影响。
4. 按需调整 `users.role` 枚举（migration）。
5. 停止旧 API，运行 `make new-module NAME=order`，然后 `make migrate-up`、`make test`、`make run`。使用登录令牌向 `/api/v1/user/orders` 发送 `POST {"title":"first"}`，再 GET 同一路径确认写入。详见[新增业务模块](docs/architecture.md#新增业务模块标准步骤)。
6. 评估示例 Todo 模块：保留作参考，或按 [docs/examples/todo-module.md](docs/examples/todo-module.md) 删除。
7. 复用原仓库的 `Migrations` CI 时，保留提交历史及 `migrations-baseline-*` 标签。仅复制源码不会带上历史升级基线，首次推送前请核对[迁移不可变闸门](docs/deploy.md#迁移不可变闸门github-侧)。

### 新项目验收

`make scaffold-smoke` 在临时目录复制 Git 已跟踪文件的工作区内容，验证改名、`.env` 初始化、空库迁移、发码注册、登录和资料查询，再生成 `order`、运行全量单测、增量迁移、重启并用原令牌验证 CRUD、页码分页和游标续读；两次启动均检查 `/health` 中注入的构建信息。不会在当前项目生成业务代码。已改名项目跳过改名，已有 `order` 模块时改用 `samplepurchase`。

以非 root 用户运行，需要 Go、Make、Bash、Git、tar、Python 3、curl、jq、支持 PostgreSQL 的 migrate，以及 PATH 中的 `initdb`、`pg_ctl`、`redis-server`。不需要 Docker；数据库与 Redis 仅使用临时 Unix 套接字，API 只监听本机回环地址，退出时清理。脚本见 [scaffold-smoke.sh](scripts/scaffold-smoke.sh)。

## License

[MIT](LICENSE)
