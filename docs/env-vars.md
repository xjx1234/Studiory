# 环境变量参考

所有环境变量均可通过 `backend/.env` 文件或系统环境变量注入。配置加载优先级：

```
环境变量 > local.yaml > {env}.yaml > base.yaml
```

> 完整配置模板见 [`backend/.env.example`](../backend/.env.example)。

> **派生别名（勿依赖）**：viper 的 `AutomaticEnv` 会为每个 YAML 键额外派生大写下划线别名（如 `database.password` → `DATABASE_PASSWORD`、`app.server_addr` → `APP_SERVER_ADDR`），且在查找顺序上**先于**显式绑定被检查——设置了别名变量会覆盖下表中的正式变量。本表只承诺显式绑定的变量名；派生别名是实现副作用，不属于对外契约。

---

## 服务

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `APP_ENV` | `development` | 否 | 运行环境：`development` / `production` / `test` |
| `SERVER_ADDR` | `:8080` | 否 | HTTP 监听地址 |
| `SERVER_READ_HEADER_TIMEOUT` | `5s` | 否 | 读取请求头超时（防 Slowloris） |
| `SERVER_READ_TIMEOUT` | `15s` | 否 | 读取完整请求（含 body） |
| `SERVER_WRITE_TIMEOUT` | `30s` | 否 | 写入响应超时；HTTP 停机排空预算取该值与 10s 的较大者，调整时同步核对[容器宽限期](deploy.md#优雅下线prestop--terminationgraceperiodseconds) |
| `SERVER_IDLE_TIMEOUT` | `120s` | 否 | keep-alive 空闲连接超时 |
| `SERVER_REQUEST_TIMEOUT` | `5s` | 否 | 单请求 context 超时（DB/Redis 调用共享该 ctx）。必须小于 `SERVER_WRITE_TIMEOUT`，超时后统一返回 503 |
| `SERVER_SEND_CODE_REQUEST_TIMEOUT` | `20s` | 否 | 仅 `/api/v1/auth/send-code` 的请求预算（同步外呼短信/邮件网关）。`0` 或留空 = 沿用 `SERVER_REQUEST_TIMEOUT`。约束：`SERVER_REQUEST_TIMEOUT` ≤ 该值 ≤ `SERVER_WRITE_TIMEOUT`，且 > `SMTP_DIAL_TIMEOUT + SMTP_SEND_TIMEOUT`；不满足则**启动直接失败** |
| `SERVER_TRUSTED_PROXIES` | 空 | **反代部署必填** | 可信反向代理/LB 的来源 IP 或 CIDR，逗号分隔（如 `10.0.0.0/8,192.168.1.10`）。为空时不信任任何代理：`X-Forwarded-For` 一律忽略，IP 限流与访问日志只认 TCP 对端地址。Gin 出厂默认信任所有代理，客户端因此可伪造 XFF 随意换限流桶，本项目启动时按本配置收紧 |
| `CONFIG_PATH` | `config` | 否 | 配置目录（`base.yaml` / `{env}.yaml` / `local.yaml` 所在目录），相对进程工作目录。一般无需修改，主要供测试与多环境目录切换 |

---

## 数据库

`DB_DRIVER` 选择数据库实现；两种驱动共用 `DATABASE_URL` / 分项配置，但 DSN 格式与迁移目录不同（MySQL 部署细节见 [deploy.md](deploy.md) 的「MySQL 部署」章节）。

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `DB_DRIVER` | `postgres` | 否 | `postgres` / `mysql`。决定仓储实现、DSN 组装与迁移目录（PG：`backend/migrations/`；MySQL：`backend/migrations/mysql/`）；其他值启动校验直接失败 |

### PostgreSQL

**方式一：完整 DSN（优先）**

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `DATABASE_URL` | — | 是 | 完整连接串，如 `postgres://user:pass@host:5432/db?sslmode=disable`；生产环境必须显式携带 `sslmode=require/verify-ca/verify-full`，启动时强制校验（缺省时 pgx 按 `prefer` 处理，会静默回落明文连接） |

**方式二：分项配置（`DATABASE_URL` 为空时生效）**

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `DB_HOST` | `localhost` | 否 | 主机 |
| `DB_PORT` | `5432` | 否 | 端口 |
| `DB_USER` | `postgres` | 否 | 用户名 |
| `DB_PASSWORD` | — | 否 | 密码 |
| `DB_NAME` | `app` | 否 | 数据库名 |
| `DB_SSL_MODE` | `disable` | 否 | `disable` / `require` / `verify-full` |
| `DB_MAX_CONNS` | `20` | 否 | 连接池上限（单池）。PG 下映射为 bun 句柄的 `MaxOpenConns`，MySQL 下映射为 `MaxOpenConns` |
| `DB_MIN_CONNS` | `2` | 否 | 最小空闲连接数。PG 下映射为 bun 句柄的 `MaxIdleConns`（不超过 `DB_MAX_CONNS`），MySQL 下映射为 `MaxIdleConns` |
| `DB_MAX_CONN_IDLE` | `10m` | 否 | 空闲连接最大存活时间 |
| `DB_MAX_CONN_LIFE` | `1h` | 否 | 连接最大存活时间 |
| `DB_STATEMENT_TIMEOUT` | `3s` | 否 | 语句预算，连接建立时下发；`0` 表示不设置。PostgreSQL：`statement_timeout`（全部语句，超时 57014）。MySQL：映射为 `max_execution_time`（毫秒；只读 SELECT，含 `SELECT ... FOR UPDATE` 的锁等待，超时 3024）与 `innodb_lock_wait_timeout`（向上取整到秒、最少 1s；DML 锁等待兜底，超时 1205）；DML 语句本身没有服务端时限，边界见下方补充说明 |

### MySQL（`DB_DRIVER=mysql`）

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `DATABASE_URL` | — | 是 | go-sql-driver DSN，如 `app:pass@tcp(host:3306)/app?parseTime=true&loc=UTC&tls=true`。**生产环境必须显式携带 `tls=true`**（启动强制校验，系统 CA 校验；私有 CA 场景当前没有注册自定义 `tls.Config` 的入口）。`parseTime` / `loc` / `time_zone` 即使不写也会被 `NormalizeMySQLDSN` 归一化补齐（DATETIME 与 PG 的 UTC 语义对齐），建议仍显式写出 |
| `DB_HOST` 等分项 | — | 否 | MySQL 下分项配置会组装成 DSN，但组装结果**不带 `tls` 参数**，无法通过生产校验——生产环境必须使用完整 `DATABASE_URL` |

补充说明：

- `DB_SSL_MODE` 仅对 PostgreSQL 生效；MySQL 的 TLS 由 DSN 的 `tls` 参数控制。
- `DB_STATEMENT_TIMEOUT` 在 MySQL 下的边界：只读 SELECT（含锁定读的锁等待）受 `max_execution_time` 约束；DML 语句本身不受约束，只有锁等待由 `innodb_lock_wait_timeout` 兜底。请求级 ctx 取消只会让驱动关闭客户端连接，不会中止服务端执行——阻塞语句持续到锁等待结束（最坏约等于该预算，此前为默认 50s）；其间锁若被释放，已取消请求的 DML 仍可能提交（实测 MySQL 8.4）。需要真正终止服务端语句只能 `KILL`。
- DSN 同名参数会被本配置覆盖：`DB_STATEMENT_TIMEOUT` 默认 `3s`（>0），连接建立时总按它下发，`DATABASE_URL` 里手写的同名参数（PG `statement_timeout`、MySQL `max_execution_time` / `innodb_lock_wait_timeout`）会被覆盖；只有显式设为 `0` 才不下发、DSN 原值生效。
- 应用运行期不需要 `multiStatements`（仓储逐条执行）；迁移 CLI 的 `mysql://` URL 形式会自动打开该选项，程序化构造迁移驱动（`WithInstance`）时需在 DSN 显式加 `multiStatements=true`，否则多语句迁移文件只执行第一条。部署、失败处置与迁移账号权限见 [deploy.md](deploy.md) 的「MySQL 部署」章节。

---

## Redis

**方式一：完整 URL（优先）**

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `REDIS_URL` | — | 是 | 完整连接串，如 `redis://:pass@host:6379/0` |

**方式二：分项配置（`REDIS_URL` 为空时生效）**

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `REDIS_HOST` | `localhost` | 否 | 主机 |
| `REDIS_PORT` | `6379` | 否 | 端口 |
| `REDIS_PASSWORD` | — | 否 | 密码 |
| `REDIS_DB` | `0` | 否 | 数据库编号 |
| `REDIS_POOL_SIZE` | `10` | 否 | 连接池大小 |
| `REDIS_READ_TIMEOUT` | `3s` | 是 | 单次 Redis 读超时，必须大于 0；若调用方截止时间更早，取较早者 |
| `REDIS_WRITE_TIMEOUT` | `3s` | 是 | 单次 Redis 写超时，必须大于 0；若调用方截止时间更早，取较早者 |
| `REDIS_KEY_PREFIX` | `app` | 是 | 业务键前缀，多项目共用 Redis 时避免冲突；不能为空，也不能含冒号或空白 |

---

## JWT

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `JWT_SECRET` | `dev-secret-change-in-production` | 单密钥模式必填 | 单密钥模式用它签发 `kid=default` 的票，并验签历史无 `kid` 票；密钥环模式下只用于验签无 `kid` 票，可显式置空禁用 |
| `JWT_ACTIVE_KID` | — | 否（配 `JWT_KEYS` 时必填） | 新票签发密钥的标识，必须出现在密钥环里；`kid` 区分大小写 |
| `JWT_KEYS` | — | 否（配 `JWT_ACTIVE_KID` 时必填） | HS256 密钥环（环境变量格式 `k2=secret2,default=secret1`，密钥用无逗号的随机字符串；YAML 支持映射）；高优先级配置整表覆盖 |
| `JWT_ACCESS_TTL` | `30m` | 否 | Access Token 有效期。必须小于 `JWT_REFRESH_TTL`；改密/降权后的权限回收最坏多等这么久 |
| `JWT_REFRESH_TTL` | `168h` | 否 | Refresh Token 有效期（7 天），同时也是 session 的**绝对**寿命（刷新不续期，见 session.md） |

### JWT 滚动轮换

以从单密钥迁移到 `k2` 为例。生产环境每把密钥都应为至少 32 字节的强随机字符串，不得使用默认开发密钥。不要给同一把旧密钥改 `kid`，也不要在相同 `kid` 下直接覆盖密钥。

1. **先预装验签密钥，不切换签发。** 在所有实例部署 `JWT_KEYS=default=<原密钥>,k2=<新密钥>` 和 `JWT_ACTIVE_KID=default`。已签发的 `kid=default` 票只查密钥环的 `default`；`JWT_SECRET` 不会为有 `kid` 的票兜底。如果还有无 `kid` 历史票，这时也继续保留原 `JWT_SECRET`。
2. **确认所有实例都加载两把密钥后再切换签发。** 保持 `JWT_KEYS` 不变，将 `JWT_ACTIVE_KID` 滚动更新为 `k2`。此时已切换和未切换的实例均能验签两种票。后续轮换用当时正在签发的 `kid` 替代本例的 `default`。
3. **旧票到期后再退役旧密钥。** 从最后一个实例停止用旧密钥签发起，至少等待旧票配置的最长有效期（通常是原 `JWT_REFRESH_TTL`，默认 7 天），再将密钥环改为只有 `k2`。确认无 `kid` 的历史票也已到期后，可显式设置 `JWT_SECRET=""`（YAML 为 `jwt.secret: ""`），关闭这条兼容路径。

配置顺序为 `base.yaml` → 环境 YAML → `local.yaml` → 环境变量。只有显式指定的 `jwt.keys` 才替换整张表：省略即继承，`keys: {}` 或 `JWT_KEYS=""` 表示清空，不会从低优先级配置补回旧密钥。清空密钥环返回单密钥模式时，也须清空 `JWT_ACTIVE_KID` 并设置安全的 `JWT_SECRET`。

[`TestJWTRollingRotation`](../backend/e2e/jwt_rotation_test.go) 通过四个 HTTP 实例验证上述过渡。测试专门留出未消费的旧 refresh，确认它在退役实例上被拒绝、在仍保留旧密钥的实例上可用，避免将重复刷新导致的拒绝误判为密钥退役。

---

## Auth

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `AUTH_MOCK_CODE_ENABLED` | `true` | 否 | 开发环境固定验证码 `123456`，**生产必须为 `false`** |
| `AUTH_MULTI_DEVICE_ENABLED` | `true` | 否 | `true`=多设备同时在线；`false`=单设备（新登录踢掉旧会话） |
| `AUTH_REDIS_FAIL_OPEN` | `true`（生产 `false`） | 否 | Redis 故障时鉴权策略：`true`=放行（可用性优先）；`false`=拒绝（安全性优先）。生产环境默认 fail-closed |
| `AUTH_REQUIRE_CODE_FOR_PASSWORD_REGISTER` | `true` | 否 | 密码注册（`grant_type=password`）是否必须先通过一次性验证码，证明持有该手机号/邮箱。`true`（默认，生产强制）：注册即归属证明，同时消除 `/register` 的账号存在性枚举 oracle；`false`：回到「只凭账号+密码就能建号」的旧行为，号码可被抢注，仅适合不对公网开放注册的部署，**production 启动校验会直接拒绝** |
| `AUTH_CODE_CHANNELS` | 空（自动） | 否 | 允许下发验证码的渠道白名单，逗号分隔（`sms,email`）。空=自动按已配置的 Provider 推导：只接 SMTP 时自动禁用 `sms`，请求短信得到 400 而不是运行期 500。显式配置时每个渠道都必须有 Provider，否则启动失败 |
| `AUTH_CODE_DAILY_LIMIT_PER_TARGET` | `10` | 否 | 同一手机号/邮箱在滚动 24 小时内的下发上限（成本保护）。`<=0` 关闭该维度，**production 启动校验要求 > 0** |
| `AUTH_CODE_DAILY_LIMIT_PER_IP` | `100` | 否 | 同一客户端 IP 在滚动 24 小时内的下发上限（所有渠道共用）。`<=0` 关闭该维度，**production 启动校验要求 > 0** |
| `AUTH_CODE_MAX_ATTEMPTS` | `3` | 否 | 单个验证码允许的错误尝试次数（按验证码键维度）。达到上限后验证码立即作废、必须重新下发；`<=0` 关闭该限制（仅建议测试/本地），**production 启动校验要求 > 0** |

---

## SMTP（验证码邮件下发，可选）

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `SMTP_HOST` | — | 否 | SMTP 服务器地址，为空则不启用邮件下发 |
| `SMTP_PORT` | `587` | 否 | SMTP 端口 |
| `SMTP_USERNAME` | — | 否 | 用户名 |
| `SMTP_PASSWORD` | — | 否 | 密码 |
| `SMTP_FROM` | `no-reply@example.com` | 否 | 发件人地址 |
| `SMTP_DIAL_TIMEOUT` | `5s` | 否 | 建立 TCP + TLS 连接的预算。配置了 `SMTP_HOST` 时必须 > 0，且与 `SMTP_SEND_TIMEOUT` 之和小于 `SERVER_SEND_CODE_REQUEST_TIMEOUT` |
| `SMTP_SEND_TIMEOUT` | `10s` | 否 | 从 EHLO 到 QUIT 的预算。配置了 `SMTP_HOST` 时必须 > 0；实际取 `min(该值, 发码请求剩余预算)`，与请求预算**共享而非相加** |

---

## OAuth

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `OAUTH_DEV_MODE` | `true` | 否 | 开发模式：直接用 `provider + open_id` 登录，**生产必须为 `false`** |
| `OAUTH_PROVIDERS` | `wechat,apple,google` | 否 | 启用的第三方登录平台，逗号分隔 |
| `OAUTH_WECHAT_APP_ID` | — | **生产必填**（启用 wechat 时） | 微信移动应用 AppID |
| `OAUTH_APPLE_CLIENT_ID` | — | **生产必填**（启用 apple 时） | Sign in with Apple 的 Services ID / Bundle ID |
| `OAUTH_GOOGLE_CLIENT_ID` | — | **生产必填**（启用 google 时） | Google OAuth Client ID（校验 `id_token` 的 `aud`） |

---

## 日志

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `LOG_LEVEL` | `info` | 否 | `debug` / `info` / `warn` / `error` |
| `LOG_FORMAT` | `console` | 否 | `console`（彩色）/ `json`（生产推荐） |

---

## 限流

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `RATE_LIMIT_PER_MINUTE` | `120` | 否 | 未登录/公开路由：每 IP 每分钟最大请求数 |
| `RATE_LIMIT_USER_PER_MINUTE` | `120` | 否 | 已鉴权 `/user`、`/admin`：每 user_id 每分钟最大请求数 |
| `RATE_LIMIT_AUTH_PER_MINUTE` | `20` | 否 | `/auth/login`、`/auth/register`：每 IP 每分钟最大请求数，**独立于公共桶**（两者共用一个桶）。每次请求都要做一次 bcrypt（cost 12，约 200–400ms），因此额度远低于普通接口；`<=0` 时也用默认 20。客户端 IP 取值遵循 `SERVER_TRUSTED_PROXIES` |
| `RATE_LIMIT_REDIS_STRICT` | `false`（生产 `true`） | 否 | Redis 限流 store 初始化（如 Lua 脚本加载）失败时是否拒绝启动：`true`=严格中止启动（生产默认，防多副本退化为独立计数）；`false`=记录 Error 并上报 `rate_limit_store_fallback_total` 后降级到内存限流（开发与显式兼容模式） |

---

## Metrics

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `METRICS_ENABLED` | `true` | 否 | 暴露 Prometheus `/metrics` 端点 |
| `METRICS_TOKEN` | — | **生产必填**（`METRICS_ENABLED=true` 时） | `/metrics` 端点 bearer token，防止绕过 Ingress 直连。仅支持 `Authorization: Bearer` 头（Prometheus `scrape_config` 的 `bearer_token`），不支持 query 参数 |

---

## Tracing（OTel）

traces-only 接入（HTTP/DB/Redis + 日志关联），语义与验证方法见 [tracing.md](tracing.md) 与 [ADR 0005](adr/0005-otel-tracing.md)。

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `TRACING_ENABLED` | `false` | 否 | 启用分布式追踪；关闭时不创建 provider、无额外 goroutine |
| `TRACING_SERVICE_NAME` | `studiory-api` | 否 | 追踪后端的服务名（`service.name`）；开启时不能为空（空值启动失败） |
| `TRACING_ENDPOINT` | `localhost:4318` | 否 | OTLP/HTTP collector：`host:port` 或完整 URL（URL 的 scheme 决定是否 TLS；省略路径自动补 `/v1/traces`）；开启时校验格式，非法值启动失败 |
| `TRACING_INSECURE` | `true` | 否 | 仅 `host:port` 形式生效：`true` 走明文 HTTP；生产环境最终走明文 `http`（含 `http://` URL）时启动打 Warn；生产建议 TLS 或内网 collector |
| `TRACING_SAMPLE_RATIO` | `1.0` | 否 | 入口采样率；开启时必须 `(0, 1]`，拒绝 0 与 NaN（启动失败）；`ParentBased(TraceIDRatioBased)`，生产按流量与成本下调 |

---

## CORS

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `CORS_ALLOW_ORIGINS` | `http://localhost:5173,http://localhost:3000` | 否 | 允许的跨域来源，逗号分隔 |
| `CORS_ALLOW_CREDENTIALS` | `true` | 否 | 是否允许携带 Cookie；为 `true` 时 `CORS_ALLOW_ORIGINS` 不能包含 `*`（浏览器规范不允许，启动时校验会拒绝） |

---

## Seed CLI（`cmd/seed` / `make seed`）

| 变量 | 默认值 | 必填 | 说明 |
|------|--------|------|------|
| `SEED_ADMIN_PHONE` | — | 否 | admin 手机号；等价于 `--phone`，命令行参数优先 |
| `SEED_ADMIN_EMAIL` | — | 否 | admin 邮箱；等价于 `--email`，命令行参数优先 |
| `SEED_ADMIN_PASSWORD` | — | 是 | admin 密码；等价于 `--password`。与注册、改密一致：8–72 字节，至少包含一个英文字母和一个数字 |
| `SEED_ADMIN_NICKNAME` | `管理员` | 否 | admin 昵称；等价于 `--nickname` |

`--phone` 与 `--email` 至少提供一个。这些变量在 `config.Load()` 加载 `.env` 之前读取，**写在 `.env` 文件里不生效**。用 Bash 交互输入，避免将明文密码写入命令历史：

```bash
(
  read -rs -p '管理员密码: ' SEED_ADMIN_PASSWORD || exit 1
  echo
  export SEED_ADMIN_PASSWORD
  SEED_ADMIN_PHONE=13800000000 make seed
)
```

---

## 生产环境必改清单

| 变量 | 原因 |
|------|------|
| `JWT_SECRET` / `JWT_KEYS` | 默认值是公开的开发密钥；所有参与签发或验签的密钥均须为 ≥32 字节的强随机字符串。密钥环模式可显式清空 `JWT_SECRET`，关闭无 `kid` 历史票兼容 |
| `AUTH_MOCK_CODE_ENABLED` | 必须为 `false`，否则任何人可用 `123456` 登录 |
| `AUTH_REQUIRE_CODE_FOR_PASSWORD_REGISTER` | 必须保持 `true`（默认）：关掉后密码注册不校验手机号/邮箱归属，攻击者可抢注他人号码，`/register` 还会变成账号存在性查询接口；production 启动校验会拒绝 `false` |
| `AUTH_CODE_DAILY_LIMIT_PER_TARGET` / `..._PER_IP` | 必须 > 0（默认 10 / 100）：这是短信/邮件成本保护；关闭后单 IP 每分钟可对 60 个不同号码发码 |
| `AUTH_CODE_MAX_ATTEMPTS` | 必须 > 0（默认 3）：单个验证码的错误尝试上限；关闭后同一验证码在 5 分钟有效期内可被无限试错 |
| `AUTH_CODE_CHANNELS` | 可选。留空时按已有 Provider 自动推导；显式写 `sms` 但未接入短信 Provider 会导致启动失败 |
| `OAUTH_DEV_MODE` | 必须为 `false`，否则可绕过第三方 token 校验 |
| `OAUTH_GOOGLE_CLIENT_ID` | 启用 google 登录时必填；未配置时 google 登录直接拒绝（`ErrNotConfigured`），生产启动时强制校验 |
| `OAUTH_APPLE_CLIENT_ID` | 启用 apple 登录时必填 |
| `OAUTH_WECHAT_APP_ID` | 启用 wechat 登录时必填 |
| `METRICS_TOKEN` | 启用 metrics 时必填，防止绕过 Ingress 直连暴露指标 |
| `AUTH_REDIS_FAIL_OPEN` | 生产默认 `false`（安全优先）；需可用性优先可设为 `true` |
| `DATABASE_URL` / `DB_PASSWORD` | 使用真实数据库凭据；PostgreSQL 的 DSN 必须显式携带 `sslmode=require/verify-ca/verify-full`，MySQL 的 DSN 必须显式携带 `tls=true`（均启动强制校验） |
| `REDIS_URL` / `REDIS_PASSWORD` | 使用真实 Redis 凭据 |
| `CORS_ALLOW_ORIGINS` | 配置为实际前端域名，不要用 `*` |
| `SERVER_TRUSTED_PROXIES` | 服务在 nginx / SLB / Ingress 之后时必须填代理网段：留空则所有用户共用代理那一个 IP 限流桶；填 `0.0.0.0/0`（等于 Gin 默认）则任何人都能伪造 XFF 绕过限流 |
