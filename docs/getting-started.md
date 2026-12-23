# 从零启动：新开发者上手手册

> 面向第一次拿到这个仓库的人：从一台干净机器到「接口能调用」的完整路径。
> 三条启动路径（纯手动 / 脚本半自动 / Docker 全栈）任选一条，验收清单相同；配置项细节见
> [环境变量参考](env-vars.md)，生产部署与迁移闸门见[部署手册](deploy.md)。

## 0. 先选路径

| 路径 | 本机需要 | 适合场景 | 入口命令 |
|------|----------|----------|----------|
| A 手动 | Go、PostgreSQL、Redis、`migrate` | 想逐步看清每一步；或完全不用 Docker | 按 A1–A6 逐条执行 |
| B 脚本半自动 | Docker + Compose v2、Go、`migrate` | 日常编码：依赖进容器，API 本地跑 | `make setup` → `make run` |
| C Docker 全栈 | Docker + Compose v2 | 快速体验 / 演示 / 验证接口 | `make up` |
| D 脚手架自检 | Go、`migrate`、`initdb`/`pg_ctl`/`redis-server` | 验证「新项目从零跑通」全链路 | `make scaffold-smoke` |

四条路径中，A/B/C 是日常启动服务：区别只在**依赖怎么起、迁移谁执行**，API 自身的启动方式（`go run` 或容器）和验收方式一致；路径 D 则在 `/tmp` 临时目录用独立 Unix 套接字隔离跑完改名、建库、迁移、注册登录与新增模块后自动清理。
路径 B/C 起的 PostgreSQL 会占用 5432、Redis 占用 6379；如果本机已有同名服务，先停掉再选。

### 标准流程（新项目视角）

从「拿到模板」到「能提交第一个业务模块」的顺序，每一步都可回退到上一步重来：

1. **取出模板**：`git clone` 本仓库（要走独立项目时改成自己的 remote）；如只复制源码目录下发，保留 `.git` 与 `migrations-baseline-*` 标签才能继续使用仓库的迁移不可变闸门。
2. **确定 module 名**：`make rename MODULE=github.com/acme/myapp`（等价于 `bash scripts/rename-module.sh ...`，只改 Go import/构建路径，目录名仍是 `backend`；脚本会内置 `go build` 自检）。
3. **准备配置**：`make init-env`（或 `cp backend/.env.example backend/.env`），按第 A2 步核对 `DATABASE_URL`、`REDIS_URL`、`JWT_SECRET`、`REDIS_KEY_PREFIX`。
4. **起依赖**：路径 A 用本机服务（A1），路径 B 用 `make compose-up`，路径 C 直接 `make up` 一步到位。
5. **执行迁移**：路径 A/B 跑 `make migrate-up`（或直接调 `migrate` CLI；路径 C 的 `migrate` 容器会自动执行），迁移必须在 API 启动前完成。
6. **启动 API**：路径 A/B 跑 `make run`（或 `cd backend && go run .`）；路径 C 已在后台容器运行。
7. **跑验收清单**：按第 5 节跑 `/health` → `/ready` → 发码/注册 → 登录 → Todo CRUD。
8. **建管理员**（需要 `/api/v1/admin/*` 接口时）：按第 A5 步跑 `make seed`。
9. **加第一个业务模块**：先停掉正在占用端口的旧 API，执行 `make new-module NAME=order`，然后 `make migrate-up && make test && make run` 验收新接口。
10. **提交前自检**：`make test`、`make openapi-check`、`make docs-check`（有 `golangci-lint` 时加跑 `make lint`），并按需补 [CHANGELOG](../CHANGELOG.md) 的「未发布」条目。

## 1. 环境检查

```bash
go version              # 1.26+（精确补丁版本见 backend/go.mod 的 toolchain 行）
make --version          # GNU Make + Bash
python3 --version       # 3.9+，make new-module / make docs-check 需要
docker compose version  # 仅路径 B/C：需要 Compose v2（up --wait）
migrate -version        # 仅路径 A/B 的迁移步骤
```

缺工具时：

| 工具 | 安装 |
|------|------|
| Go 1.26+ | [go.dev/dl](https://go.dev/dl/) |
| Docker（可选，路径 B/C） | [docker.com](https://www.docker.com/)（含 Compose v2） |
| golang-migrate 4.17+（路径 A/B） | `go install -tags 'postgres mysql' github.com/golang-migrate/migrate/v4/cmd/migrate@v4.17.0` |
| PostgreSQL 16 / Redis（路径 A） | macOS：`brew install postgresql@16 redis`；Debian/Ubuntu：`sudo apt install postgresql redis-server` |
| Python 3.9+（`make new-module`、`make docs-check`、`make scaffold-smoke`） | 系统自带，或 macOS：`brew install python`；Debian/Ubuntu：`sudo apt install python3` |
| curl / jq（`make scaffold-smoke`、接口验收） | macOS：`brew install jq`；Debian/Ubuntu：`sudo apt install curl jq` |
| golangci-lint 2.15+（可选，`make lint`） | `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest` |

> 本机 Go 低于 1.26 且 `go env GOSUMDB` 为 `off` 时，自动下载工具链会报
> `checksum database disabled by GOSUMDB=off`；执行一次 `go env -w GOSUMDB=sum.golang.org` 即可。
> golangci-lint 必须是随 go1.26 构建的 2.15+，旧版会直接拒绝分析 1.26 模块。

## 2. 路径 A：手动（依赖装在本机，不用 Docker）

目标形态：本机三个进程——PostgreSQL、Redis、API。下面全部是可直接手敲的命令；
`make` 相关目标只是同一动作的便捷封装，不想用 Make 时按注释里的等价命令执行。

### A1 起依赖并建库

```bash
# macOS
brew services start postgresql@16
brew services start redis
createdb app

# Debian/Ubuntu
sudo systemctl start postgresql redis-server
sudo -u postgres createdb app
```

### A2 生成配置

```bash
cp backend/.env.example backend/.env
```

必须按本机情况改这四个值（其余保持默认即可跑通）：

| 变量 | 说明 |
|------|------|
| `DATABASE_URL` | Homebrew 装的 PostgreSQL 没有 `postgres` 角色，超级用户是当前系统用户：`postgres://$(whoami)@localhost:5432/app?sslmode=disable` |
| `REDIS_URL` | 默认 `redis://localhost:6379/0`，本机 Redis 无密码时不用改 |
| `JWT_SECRET` | 本地随便填，生产必须换强随机串 |
| `REDIS_KEY_PREFIX` | 改成你自己的前缀（如 `myapp`），避免多项目共用一个 Redis 时键冲突 |

配置加载顺序是 `base.yaml` → `{APP_ENV}.yaml` → `local.yaml` → 环境变量（`backend/.env` 会先被读成环境变量），
共用默认值在 [base.yaml](../backend/config/base.yaml)，逐项含义见[环境变量参考](env-vars.md)。

### A3 执行迁移

`migrate` CLI 不读 `backend/.env`，连接串要显式给出：

```bash
export DATABASE_URL="postgres://$(whoami)@localhost:5432/app?sslmode=disable"
cd backend
migrate -path migrations -database "$DATABASE_URL" up
```

也可以导出同一个变量后回到仓库根目录执行 `make migrate-up`（Makefile 的 `DATABASE_URL`/`MIGRATE_DATABASE_URL`
都会被同名环境变量覆盖）。迁移只做结构变更，不写业务数据。

### A4 启动 API

```bash
make run          # 等价于 cd backend && go run .
```

`backend/.env` 会从当前工作目录被加载，因此 `make run` 和 `cd backend && go run .` 都能读到。
启动日志出现监听地址后进入第 5 节验收。

### A5 按需初始化管理员

admin 接口需要 `role=admin` 的用户；seed 参数只从命令行或 shell 环境读取，**写在 `.env` 里不生效**：

```bash
# 若是 Homebrew 本机 PG 或自定义库，先在当前 shell 导出（go run ./cmd/seed 会读 .env，但也可显式覆盖）：
SEED_ADMIN_PHONE=13800138000 SEED_ADMIN_PASSWORD='AdminPass123' make seed
```

如果不想把密码留在 shell 历史里，也可不传变量直接用 `-password` 或按[部署手册的初始化管理员](deploy.md#初始化管理员)交互读取；重复执行不会覆盖已有管理员密码。

### A6 停止

`Ctrl+C` 停 API；依赖按启动方式停（`brew services stop postgresql@16 redis` 或 `systemctl stop`）。

## 3. 路径 B：脚本半自动（依赖进容器，API 本地跑）

```bash
make setup    # init-env（复制 .env，不覆盖）→ compose-up（等 PG/Redis 就绪）→ migrate-up
make run      # 本地跑 API
```

`make setup` 里三步可拆开执行，便于定位问题：

```bash
make init-env      # 只在 backend/.env 不存在时复制
make compose-up    # docker compose up -d --wait postgres redis
make migrate-up    # 需要本机 migrate CLI；默认连 Compose 的本地库
```

- 用 Compose 的库时不需要改 `backend/.env`（默认值就是 `postgres://postgres:password@localhost:5432/app`）。
- 若改用自备 PostgreSQL：把连接串写进 `backend/.env` 的 `DATABASE_URL`，并让迁移用同一个串
  （`export DATABASE_URL=...` 后 `make migrate-up`，或 `make migrate-up MIGRATE_DATABASE_URL="..."`）。
- 只停依赖：`make compose-down`。

## 4. 路径 C：Docker 全栈

```bash
make up                          # 构建 API 镜像 + 起 PG/Redis + 迁移容器 + 启动 API
curl http://localhost:8080/health
make logs                        # 跟 API 容器日志
make down                        # 停止
```

迁移由一次性的 `migrate` 容器在 API 启动前执行（`service_completed_successfully` 依赖），失败时 API 不会启动。
Compose 里的 API 使用写死的 `APP_ENV=development` 与开发密钥（见 [docker-compose.yml](../docker-compose.yml)），
只用于本机体验；要改配置请改 compose 或注入环境变量，不要拿它当生产部署模板。

MySQL 全栈（API 监听 8081，与 PostgreSQL 版本并存）：

```bash
docker compose --profile mysql up -d --build
curl http://localhost:8081/health
```

## 5. 首次启动验收清单

新库必须先注册——验证码登录不会自动建账号。以下示例只适用于本机开发（开发环境固定验证码 `123456`，
`AUTH_MOCK_CODE_ENABLED=true`）；号码已按示例注册过时，直接从第 4 步开始。

```bash
# 1. 进程存活（不查依赖）
curl http://localhost:8080/health
# {"code":0,"message":"ok","data":{"status":"ok","service":"api","version":"unknown",...}}
# version/commit/build_time 未注入时均为 unknown，本地开发正常

# 2. 依赖就绪（按 DB_DRIVER 查数据库 + Redis）
curl http://localhost:8080/ready

# 3. 请求验证码（若返回速率限制或渠道错误，看第 7 节）
curl -X POST http://localhost:8080/api/v1/auth/send-code \
  -H "Content-Type: application/json" \
  -d '{"type":"sms","target":"13800138000"}'

# 4. 注册（开发环境固定码 123456）
curl -X POST http://localhost:8080/api/v1/auth/register \
  -H "Content-Type: application/json" \
  -d '{"grant_type":"password","phone":"13800138000","code":"123456","password":"DemoPass123"}'

# 5. 登录（响应里的 data.tokens.access_token 给下一步用）
curl -X POST http://localhost:8080/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"grant_type":"password","phone":"13800138000","password":"DemoPass123"}'

# 6. 带令牌访问（把 <access_token> 换成第 5 步返回的 data.tokens.access_token）
curl http://localhost:8080/api/v1/user/profile \
  -H "Authorization: Bearer <access_token>"

# 7. 走一遍示例模块（验证 repo/service/http 全链路与迁移）
curl -X POST http://localhost:8080/api/v1/user/todos \
  -H "Authorization: Bearer <access_token>" \
  -H "Content-Type: application/json" \
  -d '{"title":"first"}'
curl "http://localhost:8080/api/v1/user/todos?page=1&page_size=20" \
  -H "Authorization: Bearer <access_token>"
```

| 检查项 | 期望 | 不通过时先看 |
|--------|------|--------------|
| `/health` | 200，`data.status=ok` | 端口是否被占用、进程是否真的起来 |
| `/ready` | 200；依赖不通时 503 并给出原因 | `DATABASE_URL`/`REDIS_URL`、数据库是否建库、迁移是否执行 |
| `/metrics` | 200（`METRICS_TOKEN` 为空时直连；非空需 `Authorization: Bearer`） | 生产必须配置 token，见[指标](metrics.md) |
| 注册/登录 | 200 且返回 `data.tokens` | 是否 `APP_ENV=production`（固定验证码会被禁用）、手机号是否已注册 |
| Todo 创建/列表 | 200 且列表能查到刚写的行 | 迁移是否到 HEAD、令牌是否属于同一用户 |

契约与静态检查（不依赖运行中的服务）：

```bash
make openapi-check   # OpenAPI 文档合法性 + 路由操作集 + 字段级 schema 契约
make docs-check      # Markdown 链接、锚点、本机路径
make test            # go test ./...
```

## 6. MySQL 变体

两种引擎共用同一份生产代码（`internal/repo/bunstore` + 方言策略），切换只改驱动与连接串。

**手动或脚本方式（路径 A/B）**：

```bash
# 1. 启动本机 MySQL 8.4 与 Redis（或仅起容器依赖：docker compose --profile mysql up -d --wait mysql redis）
#    确保已创建数据库 app（如 mysql -u root -p -e 'CREATE DATABASE IF NOT EXISTS app;'）
# 2. 编辑 backend/.env
DB_DRIVER=mysql
DATABASE_URL=root:password@tcp(localhost:3306)/app?parseTime=true&loc=UTC

# 3. 执行 MySQL 迁移与启动 API（需要 -tags mysql 的 migrate CLI）
make migrate-up DB_DRIVER=mysql         # 自动改用 backend/migrations/mysql
make run
```

> 自备 MySQL 的用户名、密码或端口与示例不同时，同步传入 `MIGRATE_DATABASE_URL="mysql://user:pass@tcp(host:port)/app?multiStatements=true"`（`make migrate-up` 不读 `backend/.env`）。

**Docker 全栈（路径 C）**：与 PostgreSQL 版并存，API 监听 8081：

```bash
docker compose --profile mysql up -d --build
curl http://localhost:8081/health
```

MySQL 的 DSN 格式、账号权限、`NO_BACKSLASH_ESCAPES` 启动校验与超时语义差异见
[部署手册的 MySQL 部署](deploy.md#mysql-部署db_drivermysql)；能力边界见 [README](../README.md#选择数据库db_driver)。

## 7. 常见失败与处置

| 症状 | 原因 | 处置 |
|------|------|------|
| `bind: address already in use`（8080/8081） | 端口被上一个进程占用 | `lsof -nP -iTCP:8080 -sTCP:LISTEN` 后停掉；或改 `SERVER_ADDR` |
| Compose 起不来、`port is already allocated`（5432/6379） | 本机已有 PostgreSQL/Redis 在跑 | 停掉本机服务，或改用路径 A 复用已有实例 |
| `migrate: command not found` | 未安装 CLI 或不在 `PATH` | 按第 1 节的 `go install` 安装；确认 `$(go env GOPATH)/bin` 在 `PATH` |
| 迁移报 `password authentication failed` | `.env` 的账号密码与本机实例不一致 | Homebrew 用当前系统用户；用 `psql "$DATABASE_URL" -c 'select 1'` 先验证连接串 |
| 迁移报 `Dirty database version` | 上一次迁移中途失败 | 按[迁移失败处置](deploy.md#迁移失败处置dirty-状态)修复后重跑 |
| `/ready` 返回 503，日志 `connection refused` | Redis 未启动或 URL 端口不对 | 起 Redis；确认 `REDIS_URL` 的库号与密码 |
| 注册返回验证码错误 | 处于 `production`（固定码被禁用）或码已过期/超尝试次数 | 本地用 `APP_ENV=development`；重新发码 |
| 启动即退出并提示 `JWT_SECRET` | `APP_ENV=production` 拒绝默认密钥 | 生产注入强随机 `JWT_SECRET`，本地用 development |
| `docker compose up --wait` 不识别 | 装的是 Compose v1 | 升级到 Docker Compose v2（`docker compose version`） |
| `golangci-lint` 报不支持 go1.26 | lint 版本过旧 | 安装 2.15+（随 go1.26 构建） |
| `make docs-check` 报链接失效 | 移动/改名了文档 | 按提示修相对路径；不要写 `#L行号` 锚点（GitHub 无效） |

## 8. 跑通之后

1. **复制为新项目**：在副本根目录 `make rename MODULE=github.com/acme/myapp`，同步 import 与构建参数。
2. **加第一个业务模块**：`make new-module NAME=order`（生成迁移、声明式 schema、repo/service/http、OpenAPI 契约与测试），
   然后 `make migrate-up && make test`。见[新增业务模块](architecture.md#新增业务模块标准步骤)。
3. **跑更重的验证**：`make test-integration`、`make test-e2e`（需 Docker，`E2E_DB_DRIVER=mysql` 切 MySQL）、
   `make kind-smoke`（临时 kind 集群）、`make perf-baseline`（k6）。
4. **确认脚手架本身没坏**：`make scaffold-smoke` 在临时目录走完改名、空库迁移、注册登录与新模块全流程，不动当前工作区。
5. **准备部署**：先读[部署手册](deploy.md)的「生产部署要点」与[变更记录](../CHANGELOG.md)的升级提示。
