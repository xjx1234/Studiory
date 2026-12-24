# 部署与启动

本项目提供两种启动方式：**Docker 一键全栈**（推荐用于快速体验/演示）和**本地开发**（推荐用于日常编码）。
新机器从零准备环境（装工具、起本机 PostgreSQL/Redis、迁移、验收与排错）见[从零启动手册](getting-started.md)，
本文只讲部署形态与生产要点。

## 一、Docker 一键全栈

一条命令启动 API + PostgreSQL + Redis，并在 API 启动前自动完成数据库迁移：

```bash
make up
```

等价于：

```bash
docker compose --profile full up -d --build
```

启动流程（由 `depends_on` 编排）：

1. `postgres`、`redis` 启动并通过健康检查
2. `migrate` 一次性任务对 PostgreSQL 执行 `migrations/` 下的迁移，成功后退出
3. `api` 构建镜像并启动，监听 `:8080`

验证：

```bash
curl http://localhost:8080/health
# {"code":0,"message":"...","data":{"status":"ok","service":"api","version":"...","commit":"...","build_time":"..."}}

curl http://localhost:8080/ready
# 探测 PostgreSQL + Redis 连通性
```

查看 API 日志、停止：

```bash
make logs
make down
```

### 初始化管理员

全栈启动后，在仓库根目录用 Bash 交互输入初始管理员密码。与注册、改密共用校验规则：8–72 字节，至少包含一个英文字母和一个数字。请使用密码管理器生成独立的强密码。

```bash
(
  read -rs -p '管理员密码: ' SEED_ADMIN_PASSWORD || exit 1
  echo
  export SEED_ADMIN_PASSWORD
  SEED_ADMIN_PHONE=13800000000 make seed
)
```

> `make seed` 默认连接 `localhost:5432`。compose 已将 PostgreSQL 端口映射到宿主机，可直接运行。

重复执行不会修改已存在管理员的密码或昵称；若命中普通用户，命令以非零状态退出，不会自动提权。[Seed CLI 回归测试](../backend/e2e/seed_test.go) 会构建并运行真实命令，检查两种数据库中的账号、密码哈希成本和登录结果。

### 说明

- compose 中的 `api` 默认以 `APP_ENV=development` 运行，启用 mock 验证码（固定 `123456`）、OAuth dev 模式与默认 CORS，**开箱即用**。
- 默认 **多设备登录**（`AUTH_MULTI_DEVICE_ENABLED=true`），同一账号可在多台设备同时保持登录。
- `api` 与 `migrate` 服务使用 compose `profiles: ["full"]`，因此 `make compose-up` 只会启动 PostgreSQL + Redis，不会构建 API。
- 数据库迁移**不打入** API 镜像，由独立的 `migrate` 任务执行。生产环境应改由 CI/CD 流水线或 Kubernetes Job/initContainer 执行迁移。

## 二、本地开发

只用 Docker 起依赖，API 在本地用 Go 运行，便于热改与调试：

```bash
# 1. 创建 backend/.env（不会覆盖已有配置）
make init-env

# 2. 启动并等待 PostgreSQL + Redis 就绪（需要支持 up --wait 的 Compose v2）
make compose-up

# 3. 执行数据库迁移（需本地安装 golang-migrate CLI）
make migrate-up

# 4. 运行 API
make run
```

默认 Compose 开发库可直接用 `make setup` 合并前三步。自备数据库时跳过第二步；迁移命令不读取 `backend/.env`，请显式传入与应用匹配的 `MIGRATE_DATABASE_URL`。完全不用 Docker 的手动步骤与失败处置见[从零启动手册](getting-started.md)。

## 三、生产部署要点

生产环境以 `APP_ENV=production` 运行，启动时会做配置校验（`config.Validate()`），必须满足：

| 配置 | 要求 |
|------|------|
| `JWT_SECRET` / `JWT_KEYS` | 所有签发和验签密钥均须为 ≥32 字节的强随机字符串，不得使用默认开发密钥。使用密钥环时，可显式清空 `JWT_SECRET`；操作步骤见 [JWT 滚动轮换](env-vars.md#jwt-滚动轮换) |
| `AUTH_MOCK_CODE_ENABLED` | 必须为 `false` |
| `AUTH_REQUIRE_CODE_FOR_PASSWORD_REGISTER` | 必须为 `true`（默认值）：密码注册要先通过一次性验证码，证明持有该手机号/邮箱 |
| `OAUTH_DEV_MODE` | 必须为 `false` |
| `OAUTH_GOOGLE_CLIENT_ID` | 启用 google 登录时必填（强制校验 `aud`） |
| `OAUTH_APPLE_CLIENT_ID` | 启用 apple 登录时必填 |
| `OAUTH_WECHAT_APP_ID` | 启用 wechat 登录时必填 |
| `METRICS_TOKEN` | `METRICS_ENABLED=true` 时必填（`/metrics` bearer token） |
| `TRACING_*` | 可选；启用后 `TRACING_ENDPOINT`/`TRACING_SERVICE_NAME` 必填，`TRACING_SAMPLE_RATIO` 须在 `(0,1]`；内网明文 collector（`TRACING_INSECURE=true`）启动打 Warn，详见 [tracing.md](tracing.md) |
| `AUTH_REDIS_FAIL_OPEN` | 生产默认 `false`（安全优先）；可用性优先可设为 `true` |
| `CORS_ALLOW_ORIGINS` | 至少配置一个来源；`CORS_ALLOW_CREDENTIALS=true` 时不能包含 `*` |
| `REDIS_KEY_PREFIX` | 不能为空，不能含冒号或空白 |
| `REDIS_READ_TIMEOUT` / `REDIS_WRITE_TIMEOUT` | 必须大于 0（不再依赖 go-redis 默认值） |
| `RATE_LIMIT_PER_MINUTE` | 必须大于 0（公开路由按 IP） |
| `RATE_LIMIT_USER_PER_MINUTE` | 可选；未配置时默认与 `RATE_LIMIT_PER_MINUTE` 相同（已鉴权路由按 user_id） |
| `RATE_LIMIT_AUTH_PER_MINUTE` | 登录/注册按 IP 的独立配额，默认 20；每次请求含一次 bcrypt（cost 12），**不要**调到普通接口的量级。与公共桶解耦，登录与注册共用这一个桶 |
| `RATE_LIMIT_REDIS_STRICT` | 生产默认 `true`（Redis 限流脚本加载失败即拒绝启动，防止多副本退化为各自计数）；兼容部署可显式设为 `false` 允许告警降级 |
| `DATABASE_URL` / `REDIS_URL` | 不能为空；PostgreSQL 的 `DATABASE_URL` 必须显式携带 `sslmode=require/verify-ca/verify-full`，MySQL 的必须显式携带 `tls=true`（均防 TLS 被静默绕过，启动强制校验） |
| `AUTH_MULTI_DEVICE_ENABLED` | 按需设置（见下方「多/单设备 Session」） |
| HTTP 超时 | `read_timeout` ≥ `read_header_timeout`，四项均须 > 0（见下方） |
| `SERVER_SEND_CODE_REQUEST_TIMEOUT` | 可选；一旦设置须满足 `app.request_timeout` ≤ 该值 ≤ `app.write_timeout`（见下方「HTTP Server 超时」） |
| `SMTP_DIAL_TIMEOUT` / `SMTP_SEND_TIMEOUT` | 配置了 `SMTP_HOST` 时均须 > 0，且两者之和 < 发码请求预算（见下方） |

> **升级提示：`OAUTH_WECHAT_APP_SECRET` 已移除。** 旧部署的 yaml / Secret 里如果还留着该键，可直接删除：
> 配置加载按显式键名读取，不再读取该项，不会报错、也不影响启动。微信登录只使用 `OAUTH_WECHAT_APP_ID`
> （`access_token + open_id` 校验），不再有 code 换 token 的预留位。

### HTTP Server 超时

`http.Server` 的四项超时由 `app.*_timeout` 配置（环境变量 `SERVER_*_TIMEOUT`），默认值见 `config/base.yaml`：

| 配置项 | 环境变量 | 默认 | 作用 |
|--------|----------|------|------|
| `app.read_header_timeout` | `SERVER_READ_HEADER_TIMEOUT` | `5s` | 防 Slowloris，限制读取请求头 |
| `app.read_timeout` | `SERVER_READ_TIMEOUT` | `15s` | 限制读取完整请求（含 body） |
| `app.write_timeout` | `SERVER_WRITE_TIMEOUT` | `30s` | 限制写入响应，同时决定 HTTP 停机排空窗口（下限 10s） |
| `app.idle_timeout` | `SERVER_IDLE_TIMEOUT` | `120s` | keep-alive 空闲连接存活时间 |
| `app.request_timeout` | `SERVER_REQUEST_TIMEOUT` | `5s` | 单请求 context 超时（DB/Redis 共享），须小于 `write_timeout`；超时统一 503 |
| `app.send_code_request_timeout` | `SERVER_SEND_CODE_REQUEST_TIMEOUT` | `20s` | 仅 `/api/v1/auth/send-code` 的请求预算（同步外呼短信/邮件网关）；`0`/留空 = 沿用 `app.request_timeout` |

生产环境一般保持默认即可；若后续接入大文件上传，可适当调大 `read_timeout` / `write_timeout`。

**放宽某一条路由的预算只有一处写法**：`middleware.Timeout` 在创建 ctx 之前按路由模板选预算。
`context.WithTimeout` 只能缩短、不能延长已有 deadline，所以在这条全局中间件之内再挂一层更大的
`Timeout` 是静默无效的（`middleware/timeout_test.go` 里有用例钉住这一点）。

发码链路的超时必须自洽，`Validate()` 在启动阶段就断言（不满足直接拒绝启动，而不是等线上恒 503）：

```
smtp.dial_timeout + smtp.send_timeout < app.send_code_request_timeout ≤ app.write_timeout
app.send_code_request_timeout ≥ app.request_timeout
```

左侧留出的余量是给 Redis/DB 与响应写回的；右侧留不出余量时，503 信封来不及写回客户端就被
`http.Server` 关掉连接。默认值（SMTP `5s` + `10s`、预算 `20s`、`write_timeout` `30s`）满足该链，
推导关系见 `config/config_test.go` 的 `TestValidateRejectsInconsistentTimeoutBudget`。

| 配置项 | 环境变量 | 默认 | 作用 |
|--------|----------|------|------|
| `smtp.dial_timeout` | `SMTP_DIAL_TIMEOUT` | `5s` | 建立 TCP + TLS 连接的预算 |
| `smtp.send_timeout` | `SMTP_SEND_TIMEOUT` | `10s` | 从 EHLO 到 `QUIT` 的预算；`deliver` 取 `min(send_timeout, 请求剩余)`，所以它与请求预算是共享而非相加 |

未配置 `smtp.host` 的部署不受该链约束（不启用 SMTP 时这些键不参与校验），升级不会让原本正常的部署凭空启动失败。

> **升级提示：预算不自洽会拒绝启动。** 存量部署若自定义过 `SERVER_REQUEST_TIMEOUT` /
> `SERVER_WRITE_TIMEOUT`，升级后可能直接启动失败（日志会写明是哪条不等式不成立），例如把
> `request_timeout` 调到 `30s` 而 `send_code_request_timeout` 仍是默认 `20s`。处理方式是显式设置
> `SERVER_SEND_CODE_REQUEST_TIMEOUT` 让三者重新自洽，**不需要回滚版本**——启动期就拦下来，
> 正是为了避免线上 `/send-code` 恒 503 且难定位。

连接池与依赖超时：

| 配置项 | 环境变量 | 默认 | 作用 |
|--------|----------|------|------|
| `database.statement_timeout` | `DB_STATEMENT_TIMEOUT` | `3s` | 语句预算，防慢查询占满连接池；PG=`statement_timeout`，MySQL=`max_execution_time`+`innodb_lock_wait_timeout`（边界见 [env-vars.md](env-vars.md)） |
| `redis.read_timeout` | `REDIS_READ_TIMEOUT` | `3s` | 单次 Redis 读超时 |
| `redis.write_timeout` | `REDIS_WRITE_TIMEOUT` | `3s` | 单次 Redis 写超时 |

### 多/单设备 Session

通过 `AUTH_MULTI_DEVICE_ENABLED`（对应 `auth.multi_device_enabled`）控制同一账号是否允许多设备同时在线。详见 [session.md](session.md)。

| 值 | 行为 | 适用场景 |
|----|------|----------|
| `true`（默认） | 多设备：手机、电脑可同时登录，登出仅影响当前设备 | 通用 C 端产品、办公协作 |
| `false` | 单设备：新登录立即踢掉旧会话，旧设备 token 失效 | 高安全账号、单端独占 |

配置方式（任选其一）：

```yaml
# config/production.yaml 或 config/local.yaml
auth:
  multi_device_enabled: false
```

```bash
# 环境变量
AUTH_MULTI_DEVICE_ENABLED=false
```

本地验证单设备模式：

```bash
# 1. 设 AUTH_MULTI_DEVICE_ENABLED=false 后启动 API
# 2. 同一账号登录两次，分别拿到 token-A、token-B
# 3. 用 token-A 请求 /api/v1/user/profile → 401
# 4. 用 token-B 请求 /api/v1/user/profile → 200
```

> 改密、后台禁用账号会吊销**全部** session（与单/多设备模式无关）。Redis 键说明见 [redis-keys.md](redis-keys.md) 第 7 节。

构建生产镜像（以下用 `v1.0.0` 举例）：

- `VERSION` 为应用版本（带 `v`），`COMMIT` 是构建来源的完整提交号，二者不能混用。API 和迁移镜像都声明 OCI `version`、`revision` 标签。构建前确认工作区干净，两个镜像必须使用同一份源码。
- `make build` 和 Docker 未指定 `VERSION` 时保留 `dev`；直接 `go run .` 未注入构建信息时返回 `unknown`。`/health` 的 `version`、`commit`、`build_time` 用于核对实际运行版本。OpenAPI `info.version` 是不带 `v` 的契约版本，不改变 `/api/v1` 路由。

```bash
docker build \
  --build-arg VERSION=v1.0.0 \
  --build-arg COMMIT="$(git rev-parse HEAD)" \
  -t studiory-api:v1.0.0 \
  -f backend/Dockerfile backend
```

迁移独立执行（示例，使用与 compose 相同的 migrate 镜像）：

```bash
docker run --rm \
  -v "$(pwd)/backend/migrations:/migrations:ro" \
  migrate/migrate:v4.17.0 \
  -path /migrations \
  -database "$DATABASE_URL" up
```

### 阻塞性迁移的前置检查

**检查什么**：PostgreSQL 侧会被唯一索引或迁移预检拦下的历史数据有两类——归一化后相同的邮箱、归一化后相同的手机号。
归一化口径与服务层一致：邮箱是 `lower(btrim(email))`；手机号先去非数字字符，再依次剥 `0086` / `86` 前缀
（仅当剩余部分匹配 `1[3-9]\d{9}`，避免误改其他国家号码）。MySQL 侧另有 `000005` 的 role/status
大小写枚举预检，见下文「MySQL 部署」。

**发布前怎么跑**：**存在存量库时必须先跑**（每次要执行 000005 / 000007 的环境都要跑，不是一次性动作）。
两个脚本都是只读查询、口径与迁移预检完全一致，不要在别处复制 SQL：

```bash
psql "$DATABASE_URL" -f scripts/check_phone_collisions.sql
psql "$DATABASE_URL" -f scripts/check_email_collisions.sql
```

两条命令都没有输出，才可以发布。各执行路径的接入位置：
K8s 见[部署步骤第 3.5 步](#部署步骤示例)；compose 一键栈见 `docker-compose.yml` 的 `migrate` 服务注释；
本地开发在 `make migrate-up` 前手动跑一次（命令会提示）。

以上脚本是 PostgreSQL 专用（`psql` + PG 语法）；MySQL 的等价预检内嵌在 `000002`/`000003`/`000005` 迁移里，
见下文「MySQL 部署」。

**撞了怎么处置**：人工决定每组保留哪一行——登录频率高、绑定 OAuth、业务数据多的账号优先保留。
其余账号要么合并（把 `user_oauth`、业务表里的 `user_id` 改指保留行后再删），要么直接停用
（`status = 'disabled'`）而不是物理删除，避免外键与审计信息丢失。处理完重新跑上面的检查，直到无输出。

### 迁移失败处置（dirty 状态）

golang-migrate 不记录迁移文件的 checksum，只在 `schema_migrations` 里记录 `version` 与 `dirty`；
执行中途失败会停在「目标版本 + `dirty=true`」。先确认当前版本：

```bash
migrate -path backend/migrations -database "$DATABASE_URL" version
# 例：7 (dirty)
```

然后 `force` 到该版本的**前一个成功版本**再重跑——不要照抄示例里的数字，以命令输出为准：

```bash
migrate -path backend/migrations -database "$DATABASE_URL" force 6
migrate -path backend/migrations -database "$DATABASE_URL" up
```

> 锚点：当前阻塞性失败点有两个——`000005`（重复邮箱导致 `users_email_lower_key` 建不出来）与
> `000007`（手机号清洗预检撞号）。上面的示例按 000007 失败写成 `force 6`；新增迁移版本后
> 请以 `migrate version` 的输出为准，不要直接沿用文档里的数字。

不要把 `force` 到失败版本本身当成解决办法：
- 跳过 `000005`：`users_email_lower_key` 实际没有建成，大小写重复注册的口子会继续存在；
- 跳过 `000007`：数据库停在 version 6，手机号仍是带分隔符/国家码的写法，服务层按裸 11 位查询不到这些账号。

确认要承担后果时才跳过，并在后续版本里补偿。

### MySQL 部署（`DB_DRIVER=mysql`）

通用部分（迁移不可变闸门、`force` 语义、优雅下线等）与 PostgreSQL 相同，这里只列数据库差异。

**连接串**

| 项 | 要求 |
|----|------|
| `DB_DRIVER` | 必须为 `mysql`（默认 `postgres`，其他值启动校验直接失败） |
| `DATABASE_URL` | go-sql-driver DSN，如 `app:pass@tcp(mysql:3306)/app?parseTime=true&loc=UTC&tls=true`。生产启动校验要求 DSN 含字面量 `tls=true`（系统 CA 校验；私有 CA 场景当前没有注册自定义 `tls.Config` 的入口） |
| 分项配置 | `DB_HOST` / `DB_PORT` 等分项在 MySQL 下会组装成 DSN，但**不带 `tls` 参数** → 生产必须使用完整 `DATABASE_URL` |
| 时区 | `parseTime` / `loc=UTC` / `time_zone='+00:00'` 由 `NormalizeMySQLDSN` 强制补齐，保证 `DATETIME` 读写与 PG 的 UTC 语义一致；DSN 漏写也不会产生本地时区偏移 |
| `multiStatements` | 应用运行期不需要（仓储逐条执行）；迁移 CLI 的 `mysql://` URL 形式由驱动自动打开（golang-migrate v4.17.0 `database/mysql` 的 `Open` 无条件设置）；程序化构造驱动（`WithInstance`，如集成测试）必须显式在 DSN 加 `multiStatements=true`——漏掉时多语句迁移文件只会执行第一条 |

> **升级提示：`sql_mode` 含 `NO_BACKSLASH_ESCAPES` 会拒绝启动。** 应用启动时执行
> `SELECT @@sql_mode` 校验：仓储层 bun 的字符串/JSON 字面量转义依赖反斜杠模式，该 flag
> 打开时含反斜杠的入参会被静默写坏，因此不满足即启动失败并关闭连接。升级前用应用同款
> DSN/账号执行 `SELECT @@sql_mode` 检查（my.cnf、全局设置或 DSN 参数任一来源生效都会被看到），
> 含该 flag 时先去，**不需要回滚版本**——启动期就拦下来，正是为了避免坏数据静默落库。

**迁移执行**

MySQL 迁移在 `backend/migrations/mysql/`（`000001` 为压缩快照，之后按版本追加清洗/索引/标识列语义迁移），与 PG 的
`backend/migrations/` 互不影响。K8s 迁移镜像按 URL 自动选择方言：为 Job 配置独立的迁移 Secret，
将 `migrate-job.yaml` 中的 `secretKeyRef` 指向其中的 `mysql://` URL。API 仍用原始 DSN 和 `DB_DRIVER=mysql`，
不要把 API 的 DSN 直接当作迁移 URL。本地 CLI 需将 `-path` 指向该子目录：

```bash
migrate -path backend/migrations/mysql \
  -database "mysql://user:pass@tcp(mysql:3306)/app?tls=true" \
  up
```

**失败处置（dirty）**

语义与 PG 相同：golang-migrate 在 `Run` 前把「即将执行的那一版」置为 dirty，失败后先 `version`
确认停在哪一版，再 `force` 到它的**前一版**重跑：

```bash
migrate -path backend/migrations/mysql \
  -database "mysql://user:pass@tcp(mysql:3306)/app?tls=true" version
# 例：2 (dirty) —— 000002 手机号清洗预检撞号中止

migrate ... force 1
migrate ... up
```

- 失败版本取决于哪条迁移中止：`000002`（手机号）→ `2 (dirty)`；`000003`（邮箱）→ `3 (dirty)`；
  `000005`（role/status 或 provider 存在旧 ci 语义允许的大小写变体）→ `5 (dirty)`。
  示例按 `000002` 失败写成 `force 1`，实际以 `version` 输出为准，不要照抄数字。
- 不要把 `force` 到失败版本本身当解决办法：跳过 `000002`，存量手机号仍是带分隔符/国家码的写法，
  服务层按裸 11 位查不到；跳过 `000003`，存量邮箱的前导空格等脏数据不会被清洗
  （大小写重复由 `utf8mb4_unicode_ci` 唯一键兜住，但空格变体仍查不到）；
  跳过 `000005`，password_hash/open_id/provider/role/status 仍按 ci 比较，CAS 可能命中错误
  hash、大小写不同的 OAuth 身份会互相覆盖，服务层统一转小写的 provider 也可能查不到历史绑定。

`000005` 会调整 users/user_oauth 身份列的排序规则并重建 CHECK。MySQL 不保证仅改 collation 的
`MODIFY COLUMN` 一定使用 `INPLACE`/`LOCK=NONE`，尤其列上有索引或唯一键时；上线前应在
目标版本与数据量上验证实际 DDL 算法和持锁时间，必要时安排维护窗口。该迁移的
CHECK `DROP`/`ADD` 会先查 `information_schema`：若在 drop 约束后中断，按上面的 dirty
流程 `force` 到前一版重跑即可，不会因约束已缺失而再次失败。

**阻塞性预检**

PG 的 `scripts/check_phone_collisions.sql` / `check_email_collisions.sql` 是 psql 专用只读脚本，
MySQL 部署不适用。MySQL 侧预检内置在 `000002`/`000003`/`000005` 迁移里：先建临时存储过程做只读检查，
撞号、发现 role/status 大小写变体或非小写 provider 时 `SIGNAL` 输出冲突值并中止（发生在任何
`UPDATE`/`ALTER` 之前），失败即 dirty，按上一节处置。

**权限**

迁移账号与应用账号建议分开：

| 账号 | 所需权限 | 推导 |
|------|----------|------|
| 迁移账号 | 库级 `CREATE` / `ALTER` / `DROP` / `INDEX` / `REFERENCES`；`schema_migrations` 与业务表上的 `SELECT` / `INSERT` / `UPDATE` / `DELETE`；`CREATE ROUTINE` + `ALTER ROUTINE`。`GRANT ALL PRIVILEGES ON app.*` 一次覆盖 | 建表/索引/外键需要 DDL 与 `REFERENCES`；清洗迁移需要读写 `users`；版本表由驱动维护；`000002`/`000003`/`000005` 用临时存储过程承载 `SIGNAL` 预检，`CREATE PROCEDURE` / `DROP PROCEDURE` 分别要求 `CREATE ROUTINE` / `ALTER ROUTINE` |
| 应用账号 | 表级 `SELECT` / `INSERT` / `UPDATE` / `DELETE` | 运行期不执行 DDL，也不调用存储过程 |

**本地与一键栈**

compose 已有 MySQL 分支（与 PG 的 `full` profile 互斥）：

```bash
docker compose --profile mysql up -d --build   # MySQL + migrate-mysql + api-mysql（宿主机 8081）
```

本地开发用 `make migrate-up DB_DRIVER=mysql`：Makefile 会把迁移目录切到 `backend/migrations/mysql/`
并使用本机 root 的 `mysql://` URL。`make run` 前在 `backend/.env` 里设置 `DB_DRIVER=mysql` 与对应 DSN。

### 迁移不可变闸门（GitHub 侧）

[Migrations 工作流](../.github/workflows/migrations.yml) 将历史升级和不可变检查分开：

- **升级回放**：[升级测试](../scripts/migration_upgrade_test.sh)默认从当前历史中创建时间最早的 `migrations-baseline-*` 标签建库，保留旧库升级到 HEAD 的覆盖。只在手动复测时用 `UPGRADE_BASELINE_TAG` 指定起点。
- **不可变检查**：[保护脚本](../scripts/check_migrations_immutable.sh)逐一比较 HEAD 与每个可达的 `migrations-baseline-*` 快照。已有 `backend/migrations/` 下的 SQL（包括各方言子目录、up 和 down）不允许修改、删除或重命名；允许新增迁移。嵌入代码和 Go 测试不属于 SQL 快照。
- **未打标签的已合入迁移**：PR 还对比目标分支的事件 SHA 与合并结果；向已存在的默认分支推送时还对比整次推送前的 SHA。新建分支没有前一提交，普通开发分支的 push 只比对发布快照。直接推送的 CI 在推送后才执行；需要合并前强制拦截时，应保护默认分支并要求通过 PR 检查。

本地检查只读 Git 提交，不读暂存区或工作区。先取回完整历史和标签，再按需提供额外的比较起点（必须是 HEAD 的祖先）：

```bash
bash scripts/check_migrations_immutable.sh
# 在已同步目标分支的开发分支上，额外检查主分支合入后尚未打标签的迁移
MIGRATIONS_BASE_SHA="$(git rev-parse origin/main)" bash scripts/check_migrations_immutable.sh
# 用一次性 Git 仓库验证多版本、增删改名和失败分支，不需要数据库
bash scripts/test_migrations_immutable.sh
```

浅克隆、仅存在不可达标签、指定的事件基准无效或不可达均会失败。仅当仓库还没有基线标签时，首次接入可用 `MIGRATIONS_BASELINE_BOOTSTRAP=1` 临时跳过标签检查；该开关不跳过事件基准检查或升级回放。复制脚手架时请保留历史升级起点，不能用最新库快照代替旧库。

每次发布在已验收的提交上建立并推送新的 `migrations-baseline-*` 标签，保留旧标签。用仓库规则限制这些标签的创建、移动和删除，避免保护范围被意外改变。

`v1.0.0` 对应 `migrations-baseline-20261224`，覆盖 PostgreSQL 000001–000011 和 MySQL 000001–000008 的双向 SQL。发行说明 `docs/releases/**` 的变更也会触发迁移与部署验收。[首次发行工作流](../.github/workflows/release.yml)只在原仓库创建 `v1.0.0` 标签时生效；发布前核对主分支、两个标签和三个工作流，不会替派生项目发布。

**历史边界**：初始标签 `migrations-baseline-20261126` 指向恢复提交 `54038cd`。`2540e9b` 曾原地修改 `000005`，到 `54038cd` 才恢复为已发布内容，这段窗口不在闸门
可审计范围内（`schema_migrations` 也不记录 checksum，无从事后核对）。恢复靠的是人工比对，存量数据里
已存在的重复邮箱/手机号由 `000007` 的清洗兜底——**升级经过该窗口的环境仍须按上一节先跑前置检查**。
人工核对锚点：`backend/migrations/000005_identity_canonical.up.sql` 的 sha256 应为
`770848a8069b50ee81549791b79e73bc2ee8b028b3b394a6e540c3c3c1a2dc9d`。

**禁止按旧 commit sha 回滚**：回滚部署只允许退到 tag 或 `main` 上的提交。`2540e9b..54038cd` 窗口内的
旧 sha 带着已被修改又被还原的迁移文件，而闸门不覆盖该窗口、数据库也不记录 checksum——按这类 sha
回滚/重放迁移无法被任何检查发现，等于绕过本闸门。确需回滚时先确认目标提交是已发布的 tag 或当前
`main` 的祖先。

### 声明式 schema 与漂移检查

[`backend/schema/`](../backend/schema/README.md) 用声明的 SQL 文件（`postgres.sql` / `mysql.sql`）
表达「迁移链在 HEAD 的期望结构」。**执行引擎不变**——生产/测试仍由 golang-migrate 执行迁移；
声明文件只用于两件事：

- **漂移检查（CI `Migrations` workflow 的 `drift` job）**：先用 golang-migrate 把迁移链真实回放到
  PG/MySQL 服务容器，再用 `atlas schema diff` 与声明比对；改了声明没生成迁移、或手写迁移含结构
  变更却没同步声明，都会失败并打印差异语句。本地等价检查：`make schema-drift`（两库需先迁到 HEAD，
  连接串可用 `PG_URL` / `PG_DEV_URL` / `MYSQL_URL` / `MYSQL_DEV_URL` 覆盖；注意 `MYSQL_URL` 是
  Atlas 的 host:port 形式，不是 Go driver 的 `tcp(...)` 形式——CI 里两者分别由 `MYSQL_MIGRATE_URL`
  与 `MYSQL_URL` 承载）。
- **迁移生成**：改完声明后运行 `make schema-gen NAME=<slug> DB_DRIVER=<postgres|mysql>`，按下一个
  六位序号生成 `*.up.sql` / `*.down.sql`（up = 库→声明，down = 声明→库），人工评审后提交。

维护口径与**手写迁移（数据清洗/预检类，不参与生成）清单**见
[backend/schema/README.md](../backend/schema/README.md)。要点：纯数据迁移回放后结构不变，漂移检查
自然通过；含结构变更的手写迁移必须把结构同步进声明。Atlas 版本以
[`.github/workflows/migrations.yml`](../.github/workflows/migrations.yml) 的 `ATLAS_VERSION` 为单一来源。

## 四、Kubernetes 部署示例

示例清单位于 [`deploy/k8s/`](../deploy/k8s/)，包含 Deployment（探针 + 资源限制 + 优雅下线 + 反亲和）、Service、ConfigMap（非敏感配置）、Ingress（域名 + TLS）、PodDisruptionBudget、NetworkPolicy（可选隔离）、ServiceMonitor（可选）、迁移 Job 与 Secret 模板。

### 迁移与发布约束

- API 和迁移镜像从同一份代码构建，使用相同的不可变版本（如提交 SHA，仓库禁用覆盖标签）。[迁移镜像](../backend/Dockerfile.migrate) 只打包迁移工具、入口脚本及两套 SQL，分别位于 `/migrations/postgres` 和 `/migrations/mysql`。不再创建或挂载迁移 ConfigMap；API 容器不执行迁移。
- [迁移脚本](../scripts/k8s-migrate.sh) 需要 Bash、`kubectl` 和 `jq`。在当前 kubectl 上下文和命名空间使用 `create` + `generateName`，只检查这次创建的 Job。不要对 `migrate-job.yaml` 用 `apply`。完成的 Job 保留 24 小时供排查，不会被下次发布复用。**同一数据库的发布仍需串行**，避免旧版本晚于新版本部署。
- 仅 `Complete=True` 允许继续；创建或查询失败、`Failed=True`、超时均中止发布。等待默认 120 秒，可设置 `MIGRATION_TIMEOUT_SECONDS`。超时不会删除或中断正在迁移的 Job，重试前用 `kubectl describe <脚本输出的资源名>` 和 `kubectl logs <资源名>` 确认状态；若库已 dirty，按上文处置。
- 两个 Pod 都禁用 ServiceAccount 令牌自动挂载，指定非 root UID/GID `10001` 和 `RuntimeDefault` seccomp。容器丢弃全部 capabilities、禁止提权且只读根文件系统。迁移 Job 仅注入 `DATABASE_URL`，不读取 JWT、Redis 或 OAuth 凭据。默认示例使用 PostgreSQL；也可将 Job 的 `secretKeyRef` 指向单独的迁移账号。

### kind 部署验收

在仓库根目录运行 `make kind-smoke`，需要 Docker、kind、kubectl、Bash、jq、OpenSSL 和 Git。推荐使用 Linux；[验收工作流](../.github/workflows/acceptance.yml) 固定 kind v0.33.0、Kubernetes v1.35.8 和对应 kubectl，并校验下载摘要。宿主内核需要支持 kindnet 的网络策略执行，若实际流量未被阻断，验收会失败而不会跳过。

[测试脚本](../scripts/kind-smoke.sh) 使用随机集群名、独立 `KUBECONFIG` 和临时密钥，不读取部署用 `secret.yaml`，不推送镜像。结束后删除测试集群、临时凭据和本次构建的镜像标签。

1. 在 `default` 中启动[仅测试用的 TLS PostgreSQL 和 Redis](../tests/k8s/dependencies.yaml)，在启用 `restricted` 的 `smoke` 命名空间应用项目 ConfigMap 和 NetworkPolicy。API 使用生产模式；SMTP 和 OAuth 仅填入启动所需占位值，不实际发送邮件或调用第三方。
2. 用同一个[探针 Pod](../tests/k8s/probe.yaml)访问同一 Redis：未打标签时可用，套用迁移 Pod 标签后不可用，移除标签后恢复。真实迁移 Job 还必须能解析 DNS 并访问 PostgreSQL。
3. 通过与正式部署相同的[发布脚本](../scripts/k8s-release.sh)部署 A，检查两个副本及 Service 的 `/health` 版本、`/ready` 两项依赖。将测试数据库名临时换成不存在的库，确认 Job 进入 Failed、Deployment 代数未变且 A 仍正常工作。
4. 恢复连接并滚动发布 B，检查版本、就绪副本、迁移表及三个独立 Job（两次成功、一次预期失败）。A、B 使用相同提交和不同构建版本号，验证发布流程而非跨版本 SQL 兼容；后者由 `Migrations` 工作流单独验证。

只想离线检查清单与失败分支时运行 `bash scripts/test-k8s-migrate.sh`，它不会创建集群，也不能证明 CNI 已生效。

### 探针约定

| 探针 | 路径 | 作用 | 失败后果 |
|------|------|------|----------|
| **liveness** | `GET /health` | 进程是否存活（不查 PG/Redis） | kubelet **重启** Pod |
| **readiness** | `GET /ready` | 并发探测 PG + Redis | 从 Service **摘除**流量，不重启 |

`/ready` 并发执行所有探针（共享 2s 预算），响应 `data.checks` 逐项返回 `name`、`ok`、`latency_ms`；
任一失败即 503，但不会中断其他探针——运维能直接看出是哪个依赖挂了。失败原因只回显「不可用/未初始化」，
底层错误（连接串、内网地址）只写日志，避免从无鉴权的探活端点泄露内部信息。

Redis 的连接建立（含 TLS 握手）与命令读写遵守调用方截止时间。即使已有连接不回包，探针也不必等完默认 3s 的单次读超时。新增探针必须将传入的 context 透传至驱动；处理器会等待所有探针退出，不在后台遗留阻塞的工作。

与 Docker 镜像内置 `HEALTHCHECK`（仅 `/health`）一致；K8s 额外用 `/ready` 做依赖就绪判断，避免数据库未连通时仍接收请求。

推荐参数（已写入 `api-deployment.yaml`，可按集群调整）：

| 参数 | liveness | readiness | 说明 |
|------|----------|-----------|------|
| `initialDelaySeconds` | 10 | 5 | 启动宽限期 |
| `periodSeconds` | 30 | 10 | 检查间隔 |
| `timeoutSeconds` | 3 | 3 | 单次超时（与 `SERVER_READ_HEADER_TIMEOUT=5s` 兼容） |
| `failureThreshold` | 3 | 3 | 连续失败次数 |

> 若冷启动较慢（大镜像、节点资源紧张），可增大 `initialDelaySeconds` 或增加 `startupProbe`（先探测 `/health`，成功后再启用 liveness/readiness）。

### 资源限制

`api-deployment.yaml` 默认：

| | CPU | 内存 |
|---|-----|------|
| requests | 100m | 128Mi |
| limits | 500m | 512Mi |

Go API 通常内存占用不高；高并发或大量连接时可按 Prometheus / 压测结果调高 `limits`，并同步调整 `database.pool.max_conns`、`redis.pool_size`。

`migrate-job.yaml` 默认资源限制为 `requests: 50m/64Mi`、`limits: 250m/256Mi`，足够常规 schema 迁移；若存量表数据清洗或索引重建耗时较高，可按库大小适当放大。

### 优雅下线（preStop + terminationGracePeriodSeconds）

滚动发布/缩容时，kubelet 发 SIGTERM 与 Service/kube-proxy/Ingress 摘除该 Pod 的 Endpoint 是**并行**发生的，
没有严格的先后顺序保证——如果 App 收到 SIGTERM 立刻退出，仍可能有新请求在摘流生效前被转发进来。

`api-deployment.yaml` 用一个简单的 `preStop: sleep 5` 缓解：

```yaml
lifecycle:
  preStop:
    exec:
      command: ["sh", "-c", "sleep 5"]
```

默认时间线：`preStop` 等待摘流 5s（进程仍可能接收请求）→ SIGTERM 关闭监听 → HTTP 在途请求排空（最多 30s）→ 停止补偿循环（最多等 5s）→ 追踪刷新（最多 5s）→ 关闭 DB/Redis。

- HTTP 等待上限为 `max(10s, SERVER_WRITE_TIMEOUT)`，默认 30s，覆盖普通请求 5s 和发码请求 20s。等待上限不是固定延迟；没有在途请求时会提前结束。它不延长请求本身的预算。
- 超时或 HTTP 排空失败时，强制关闭剩余 HTTP 连接后继续清理。排空失败、补偿器停止超时、追踪刷新或 Redis 关闭失败时，进程记录错误并以状态码 1 退出，不再打印「服务已安全退出」。连接中断不表示已提交的业务操作被回滚。
- K8s 的 `terminationGracePeriodSeconds` 设为 **50s**（5 + 30 + 5 + 5 + 5s 余量）。Compose 的两个 API 服务无 preStop，`stop_grace_period` 均为 **45s**。自定义写超时或清理时长时要同步调整部署配置，否则进程可能被强杀。

[SIGTERM 验收](../backend/e2e/shutdown_test.go) 在 Unix 上启动 API 子进程，用 `100 Continue` 确认请求已到达。登录用例验证排空后另一实例仍可使用新会话；发码用例在监听关闭后继续等待 11s 才提交正文，验证超过旧 10s 窗口仍可正常响应。测试不模拟 Kubernetes 摘流传播时间。

### 反亲和（podAntiAffinity）与 PodDisruptionBudget

- **podAntiAffinity**（软约束）：尽量把 `studiory-api` 的多个副本调度到不同节点，避免单节点故障时全部实例同时下线。用
  `preferredDuringSchedulingIgnoredDuringExecution` 而非 `required`，小集群节点数不够时也能正常调度，只是不保证严格分散。
- **PodDisruptionBudget**（[`pdb.yaml`](../deploy/k8s/pdb.yaml)）：限制节点维护 drain、`cluster-autoscaler` 缩容等
  **自愿驱逐**同时踢掉的副本数（`minAvailable: 1`），不影响 kubelet 对故障 Pod 的强制驱逐，也不影响 Deployment
  自身滚动发布。副本数调多后建议改成百分比形式的 `maxUnavailable`。

```bash
kubectl apply -f deploy/k8s/pdb.yaml
```

### Prometheus 抓取

`/metrics` 的抓取方式二选一，不要同时启用：

- **经典 Prometheus**（`kubernetes_sd_configs`）：`api-deployment.yaml` 的 Pod template 已经带了
  `prometheus.io/scrape`、`prometheus.io/port`、`prometheus.io/path` annotation，配合对应的 relabel 规则即可自动发现。
  但 `METRICS_ENABLED=true` 时 `/metrics` 需要 Bearer token，annotation 本身不携带凭据，scrape_config 必须补上鉴权：

  ```yaml
  scrape_configs:
    - job_name: studiory-api
      kubernetes_sd_configs: [{ role: pod }]
      authorization:
        type: Bearer
        credentials_file: /etc/prometheus/secrets/metrics-token   # 内容即 METRICS_TOKEN
      relabel_configs:
        - source_labels: [__meta_kubernetes_pod_annotation_prometheus_io_scrape]
          action: keep
          regex: "true"
  ```

  也可以改用 `bearer_token_file`；两种写法都需要把 Secret 里的 `METRICS_TOKEN` 挂进 Prometheus。

  > ⚠️ `secret.example.yaml` 里的 `METRICS_TOKEN` 是公开的占位值，必须在部署前替换。
  > 示例 [`ingress.yaml`](../deploy/k8s/ingress.yaml) 通过 nginx 的 `server-snippet` 拒绝 `/metrics`。若集群不支持该注解，需另行限制外部访问，例如让 Ingress 只转发 `/api`。NetworkPolicy 不能按 HTTP 路径隔离 `/metrics`。

- **Prometheus Operator**：应用 [`service-monitor.yaml`](../deploy/k8s/service-monitor.yaml)（需要集群已安装
  `ServiceMonitor` CRD）。该文件已声明 `bearerTokenSecret` 指向 `studiory-api-secret` 的 `METRICS_TOKEN`，
  与 Secret 模板、启动校验三处使用同一个键名：

```bash
kubectl apply -f deploy/k8s/service-monitor.yaml
```

### ConfigMap 与 Secret（配置分离）

API 的 `APP_ENV=production`、`SERVER_ADDR=:8080` 由 [Deployment](../deploy/k8s/api-deployment.yaml) 的 `env` 显式设置。不要在以下两个 `envFrom` 来源重复配置；变更监听端口时也要核对容器端口、Service、探针、监控和网络策略。

| 来源 | 文件 | 存放内容 | 更新方式 |
|------|------|----------|----------|
| **ConfigMap** | [`configmap.yaml`](../deploy/k8s/configmap.yaml) | 非敏感配置：`LOG_FORMAT`、`AUTH_MOCK_CODE_ENABLED`、`AUTH_MULTI_DEVICE_ENABLED`、`OAUTH_DEV_MODE`、`CORS_ALLOW_ORIGINS`、`RATE_LIMIT_*`、`SERVER_TRUSTED_PROXIES`、`TRACING_*` 等 | `kubectl apply -f` |
| **Secret** | [`secret.example.yaml`](../deploy/k8s/secret.example.yaml) | 敏感凭据：`DATABASE_URL`、`REDIS_URL`、`JWT_SECRET`（及可选 `JWT_ACTIVE_KID` / `JWT_KEYS`）、`METRICS_TOKEN`、`OAUTH_*` 凭据 | 复制为 `secret.yaml` 编辑后 apply |

> 从旧模板升级时，把原 Secret 中的 CORS、认证开关和限流配置迁到 ConfigMap，并从实际 Secret 中删除这些同名键，否则旧值仍会覆盖 ConfigMap。

```bash
kubectl apply -f deploy/k8s/configmap.yaml

# 仅首次部署时复制，勿覆盖已有密钥
test -f secret.yaml || cp deploy/k8s/secret.example.yaml secret.yaml
# 编辑 secret.yaml 后：
kubectl apply -f secret.yaml
```

ConfigMap 和 Secret 作为环境变量注入，更新后需依次执行 `kubectl rollout restart deployment/studiory-api` 和 `kubectl rollout status deployment/studiory-api`，确保所有副本加载完毕。

从单密钥切换时，先在 `JWT_KEYS` 中以 `default` 保留原密钥并预装 `k2`，保持 `JWT_ACTIVE_KID=default`。所有实例完成滚动重启后才能切到 `k2` 并再次滚动重启。旧票到期后再退役 `default`；`JWT_SECRET` 仅对无 `kid` 历史票兜底。各阶段的等待时间和操作见 [JWT 滚动轮换](env-vars.md#jwt-滚动轮换)。

### NetworkPolicy（可选）

在支持 NetworkPolicy 的 CNI 上，先调整并应用[网络策略](../deploy/k8s/network-policy.yaml)，再创建迁移 Job。策略按 `spec.template.metadata.labels` 选择同一命名空间的 Pod，而非 Job 自身的标签。

- 示例默认按端口过滤，API 的 TCP 8080 未限定来源，出站端口也未限定目的地址。生产环境按实际拓扑配置 `from` / `to`，尤其要核对 Ingress、Prometheus、DNS 和数据库。使用 MySQL 时，API 和迁移 Job 都要调整数据库出站端口。
- API 仅在启用相应服务时才需要放行 SMTP STARTTLS（默认 TCP 587）或内网 OTLP/HTTP（示例 TCP 4318）。TCP 465 仅适用于另行接入的隐式 TLS 客户端，内置 SMTP 不使用该模式。迁移 Job 不需要这些端口。

### Ingress（域名 + TLS）

[`ingress.yaml`](../deploy/k8s/ingress.yaml) 提供了基于 ingress-nginx 的 Ingress 模板，包含：

- HTTPS 重定向（`ssl-redirect: true`）
- 请求体大小限制（`proxy-body-size: 10m`）
- 限速（`limit-rps: 10`，`limit-burst: 20`）
- 超时与后端 `SERVER_READ/WRITE_TIMEOUT` 对齐
- TLS 证书引用（手动创建或 cert-manager 自动签发）

使用前需修改 `spec.rules.host` 和 `spec.tls.hosts` 为实际域名，并确保集群已安装 Ingress Controller。

```bash
# 安装 ingress-nginx（如尚未安装）
helm install ingress-nginx ingress-nginx/ingress-nginx \
  -n ingress-nginx --create-namespace

# TLS 证书（二选一）
# 方式一：手动创建
kubectl create secret tls studiory-tls \
  --cert=path/to/tls.crt --key=path/to/tls.key

# 方式二：cert-manager 自动签发（需先安装 cert-manager）
# 参考 https://cert-manager.io/docs/installation/

# 应用 Ingress
kubectl apply -f deploy/k8s/ingress.yaml
```

> 如果使用云厂商 Ingress Controller（如 AWS ALB、GCP GCE），需调整 `ingressClassName` 和 annotations。

#### 让应用认识真实客户端 IP（`SERVER_TRUSTED_PROXIES`）

Gin 默认信任所有代理，本项目已改为按 `SERVER_TRUSTED_PROXIES` 收紧：不配置时**不信任任何代理**，
`X-Forwarded-For` 被完全忽略，IP 限流与访问日志只认 TCP 对端地址。这在直连场景是安全的，
但经 Ingress 转发时所有请求的对端都是 Ingress Pod，用户会共用同一个限流桶（启动日志会给出 Warn）。

示例 ConfigMap 因此**预置了一组可用默认值**，而不是留空：

```yaml
# deploy/k8s/configmap.yaml
data:
  SERVER_TRUSTED_PROXIES: "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"
```

选择理由：

- **为什么给默认值而不是设为必填**：设为必填会让"照抄清单部署"重新变成启动失败或全站单桶，
  与本模板"开箱可跑"的目标冲突；而写死某个 CNI 网段（如 `10.244.0.0/16`）只对 Flannel 成立，
  Calico 默认的 `192.168.0.0/16`、k3s 的 `10.42.0.0/16` 都会落空。
- **为什么是 RFC1918 而不是 `0.0.0.0/0`**：公网来源永远不在列表里，外部客户端无法通过伪造
  `X-Forwarded-For` 绕过限流——这正是原始漏洞的利用面；私网段覆盖了常见 CNI 的 Pod/Node 地址。
- **代价**：如果 TCP 对端落在私网（例如办公网直连 NodePort），该客户端仍可伪造 XFF。
  生产应把列表收窄到真实代理网段来消除这一点：

```yaml
# 例：只看 ingress-nginx 的 Pod CIDR
SERVER_TRUSTED_PROXIES: "10.244.0.0/16"
```

填写原则：只写真正可控的代理地址（CNI Pod/Node CIDR 或上游 LB 的 IP 段）。
切勿写 `0.0.0.0/0` —— 那等于把 Gin 的出厂隐患放回来，任何人都能用一个请求头指定自己的限流桶。
ingress-nginx 默认会把真实客户端追加进 `X-Forwarded-For`，Gin 从右向左跳过可信代理后取到的
就是真实客户端，因此 Ingress 侧无需额外 annotations；改完记得
`kubectl rollout restart deployment/studiory-api`。

### 部署步骤（示例）

```bash
# 1. 从同一份干净的代码构建并推送 API 和迁移镜像
set -euo pipefail
VERSION=v1.0.0  # 示例：发布时替换为实际版本；每个版本只发布一次
test -z "$(git status --porcelain)" || { echo '请先清理工作区' >&2; exit 1; }
COMMIT=$(git rev-parse HEAD)
API_IMAGE="registry.example.com/studiory-api:$VERSION"
MIGRATE_IMAGE="registry.example.com/studiory-migrate:$VERSION"
docker build \
  --build-arg VERSION="$VERSION" --build-arg COMMIT="$COMMIT" \
  -t "$API_IMAGE" \
  -f backend/Dockerfile backend
docker build --build-arg VERSION="$VERSION" --build-arg COMMIT="$COMMIT" \
  -t "$MIGRATE_IMAGE" -f backend/Dockerfile.migrate backend
for image in "$API_IMAGE" "$MIGRATE_IMAGE"; do
  test "$(docker image inspect -f '{{ index .Config.Labels "org.opencontainers.image.version" }}' "$image")" = "$VERSION"
  test "$(docker image inspect -f '{{ index .Config.Labels "org.opencontainers.image.revision" }}' "$image")" = "$COMMIT"
done
docker push "$API_IMAGE"
docker push "$MIGRATE_IMAGE"

# 2. 创建 ConfigMap（非敏感配置）。生产启动要求真实验证码服务商；
# 使用内置 SMTP 时先填写 SMTP_HOST / SMTP_PORT / SMTP_FROM，账号密码放 Secret。
# 同时按需调整 OAUTH_PROVIDERS、CORS、可信代理和 NetworkPolicy 出站规则。
kubectl apply -f deploy/k8s/configmap.yaml

# 3. 首次发布前按 deploy/k8s/secret.example.yaml 准备 secret.yaml（勿提交真实密钥）
# 必须替换其中的占位值：JWT_SECRET、METRICS_TOKEN（可用 `openssl rand -hex 32` 生成）、
# DATABASE_URL、REDIS_URL，以及 ConfigMap 的 OAUTH_PROVIDERS 中每个渠道对应的凭据。
# 不需要某个 OAuth 渠道时，从 configmap.yaml 的 OAUTH_PROVIDERS 里移除它即可。
# 编辑 secret.yaml 后：
kubectl apply -f secret.yaml

# 可选：按上文核对 CNI、命名空间和依赖端口，首次发布也要在创建迁移 Job 前应用。
# kubectl apply -f deploy/k8s/network-policy.yaml

# 3.5 仅存量 PostgreSQL 库必须执行（全新空库跳过；MySQL 在迁移内预检）。
# 另开终端运行 kubectl port-forward svc/postgres 5433:5432，确认就绪后再执行下列检查。
# 按实际环境设置 PGUSER / PGDATABASE，通过 .pgpass 提供密码，检查结束后停止转发。
for check in scripts/check_phone_collisions.sql scripts/check_email_collisions.sql; do
  conflicts=$(psql -XAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 5433 -f "$check")
  if [[ -n $conflicts ]]; then
    echo "$check 检测到冲突，请按「阻塞性迁移的前置检查」处置后再发布" >&2
    exit 1
  fi
done

# 4–5. 确认当前 kubectl 上下文、命名空间和镜像版本后执行。
# 创建新迁移 Job，成功后才更新 Service、API 和 PDB，并等待滚动发布完成。
bash scripts/k8s-release.sh "$API_IMAGE" "$MIGRATE_IMAGE" || exit 1
# 若使用 Prometheus Operator：
# kubectl apply -f deploy/k8s/service-monitor.yaml

# 6. 配置 Ingress（域名 + TLS）
# 编辑 deploy/k8s/ingress.yaml 中的 host 和 TLS 配置后：
kubectl apply -f deploy/k8s/ingress.yaml

# 7. 验证（待端口转发就绪后再执行 curl）
kubectl port-forward svc/studiory-api 8080:80 &
curl -s http://localhost:8080/health
curl -s http://localhost:8080/ready
```

### 说明

- PostgreSQL / Redis 需由集群内其他 Helm Chart 或托管服务提供；Secret 中的 `DATABASE_URL`、`REDIS_URL` 指向对应地址。
- 生产务必设置 `APP_ENV=production` 及第三节所列安全项；[`configmap.yaml`](../deploy/k8s/configmap.yaml) 已默认关闭 mock 验证码与 OAuth dev 模式。
- `/metrics` 生产环境需配置 `METRICS_TOKEN` bearer token（应用层保护），并配合 [`network-policy.yaml`](../deploy/k8s/network-policy.yaml) / 内网 ServiceMonitor 限制访问，见 [metrics.md](metrics.md)。
- 滚动发布时，旧 Pod 在 `readinessProbe` 失败期间自动摘流；新 Pod 通过 `/ready` 后才接流量。
