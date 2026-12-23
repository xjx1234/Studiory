# Studiory 技术学习指南

本文档从脚手架代码中提炼核心技术点，面向想学习 Go 工程化实践的开发者。每个章节先讲原理，再结合项目代码说明。

---

## 目录

1. [分层架构与依赖注入](#1-分层架构与依赖注入)
2. [配置系统](#2-配置系统)
3. [安全体系](#3-安全体系)
4. [测试策略](#4-测试策略)
5. [CI 流水线与契约校验](#5-ci-流水线与契约校验)
6. [容器化部署](#6-容器化部署)
7. [可观测性](#7-可观测性)
8. [实战：新增业务模块（make new-module）](#8-实战新增业务模块make-new-module)
9. [设计模式速查](#9-设计模式速查)

---

## 1. 分层架构与依赖注入

### 1.1 分层结构

```
main.go
  └── internal/app/app.go          ← 应用容器（装配一切）
        ├── internal/http/          ← Handler 层（路由 + 请求解析 + 响应）
        ├── internal/service/       ← 业务逻辑层（auth / user / admin / todo）
        │     └── domainerr/        ← 领域错误码（HTTP 无关）
        ├── internal/repo/          ← 数据访问接口层
        │     ├── bunstore/         ← 唯一实现（bun + 方言策略接缝）
        │     └── conformance/      ← 双引擎共享 conformance 套件
        ├── internal/store/         ← 基础设施连接（PG/MySQL pool、Redis client）
        ├── internal/telemetry/     ← OpenTelemetry 装配（provider / 导出器 / no-op 关闭态）
        ├── internal/metrics/       ← Prometheus 指标
        ├── internal/config/        ← 配置加载 + 启动校验
        ├── internal/scaffold/      ← 脚手架端到端回归（测试专用）
        ├── e2e/                    ← 真实容器全链路测试
        └── pkg/                    ← 公共工具包（errcode / resp / validator / i18n / pagination）
```

**原则**：每一层只依赖直接下层，绝不跳层调用。Handler 不直接碰 Repo，Service 不知道 HTTP 请求的存在。

### 1.2 依赖注入：Deps 聚合

`internal/http/deps.go` 定义路由器自身需要的**全局共享**依赖，业务 service 由各模块自己持有：

```go
type Deps struct {
    Cfg    *config.Config
    Logger *zap.Logger

    MetricsMiddleware   gin.HandlerFunc  // 可选
    MetricsHandler      http.Handler     // 可选
    ReadyChecks         []ReadyCheck

    Modules []Module  // /api/v1 下的业务路由模块（各模块自带路由级鉴权与限流）
}

// internal/http/module.go
type Module interface {
    Name() string
    Register(v1 *gin.RouterGroup) error
}
```

**关键设计**：
- Handler 依赖的是 **service 接口**而非具体实现（`NewOrderHandler(orderservice.Service)`），完全不知道实现细节
- 新增业务模块只需实现 `Module` 并在 `app.New` 的 `Modules` 列表追加一项（`make new-module` 会自动生成并接线），`Deps` / `router.go` 都不用改
- 模块缺依赖时 `Register` 返回错误，启动阶段即失败；测试可用 fake service 组装模块

### 1.3 应用容器：app.go 的装配流程

`internal/app/app.go` 是整个应用的"组装车间"：

```go
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*App, error) {
    // 1. 初始化追踪：未启用时 no-op；endpoint/采样率非法直接启动失败
    tel, err := telemetry.Setup(ctx, telemetry.Options{ /* service/env/endpoint/ratio */ })

    // 2. 连接基础设施：DB 由仓储工厂按 DB_DRIVER 装配（两种驱动共用 bunstore）
    opened, err := storagefactory.Open(ctx, storagefactory.Options{
        Driver: cfg.DBDriver, DatabaseURL: cfg.DatabaseURL,
        TracerProvider: tel.TracerProvider(), // SQL span 由 bun otel hook 产出
        // ... 连接池参数
    }, logger)
    rdb := store.NewRedis(ctx, cfg.RedisURL, /* ... */)

    // 3. 取 Repo 层（bunstore 的方言由工厂选择）
    storage := opened.Storage

    // 4. 创建 Service 层（Option 模式注入依赖）
    authSvc := authservice.New(storage.Users(), rdb,
        authservice.WithTokenIssuer(tokenIssuer),
        authservice.WithOAuthRepo(storage.OAuth()),
        authservice.WithSessionStore(sessionStore),
        authservice.WithLogger(logger),
        // ... 更多 Option
    )

    // 5. 组装 Deps（全局依赖 + 模块列表）
    deps := &internalhttp.Deps{
        Cfg:    cfg,
        Logger: logger,
        Modules: []internalhttp.Module{
            internalhttp.AuthModule{Svc: authSvc, PublicRateLimit: publicRateLimit, AuthRateLimit: authRateLimit},
            // ... 其余模块
        },
    }

    // 6. 构建路由 + HTTP Server
    router := internalhttp.NewRouter(deps)
    server := &http.Server{Addr: cfg.ServerAddr, Handler: router, ...}

    return &App{Router: router, Server: server, Telemetry: tel, ...}, nil
}
```
**学习要点**：`app.New()` 是唯一知道所有具体类型的地方。其它层只通过接口交互。关闭顺序固定为：停 HTTP → 关 Store/Redis → 最多 5s flush 未导出的 span（`Telemetry.Shutdown`），启动中途失败则由 defer 用 2s 预算兜底，避免批处理 goroutine 泄漏。

### 1.4 Option 模式

每个 Service 都用 Option 函数模式管理可选依赖：

```go
type Option func(*AuthServiceImpl)

func WithLogger(logger *zap.Logger) Option {
    return func(s *AuthServiceImpl) {
        s.SetLogger(logger)
    }
}

func WithSessionStore(store *session.Store) Option {
    return func(s *AuthServiceImpl) {
        s.sessions = store
    }
}

// 使用
func New(users repo.UserRepo, rdb redis.UniversalClient, opts ...Option) Service {
    s := &AuthServiceImpl{
        users:    users,
        rdb:      rdb,
        codePrefix: "app",       // 默认值
        allowMockCodeFallback: true,
    }
    for _, opt := range opts {
        opt(s)
    }
    return s
}
```

**优势**：
- 必填依赖（`users`、`rdb`）放函数参数，编译时检查
- 可选依赖（logger、session、oauth）用 Option 注入，不使用时零值
- 新增依赖只需新增一个 Option 函数，不改 `New` 签名

### 1.5 错误传播链

```
sql.ErrNoRows / 驱动错误
    ↓ bunstore/wrapErr()（映射委托方言策略）
repo.ErrNotFound              ← 数据访问层错误
    ↓ service 层判定（errors.Is）
domainerr.Error{Code, Msg}    ← 领域错误：Kind + 仅供日志的 Msg/cause
    ↓ handler 层 failDomain()
errcode.Error                 ← HTTP 适配层：业务码 + HTTP 状态 + i18n MsgID
    ↓ resp.Fail(c, err)
JSON: {"code":30001, "message":"未找到资源"}   ← 前端只看 code
```

- service 层**不得**导入 `pkg/errcode`：golangci-lint 的 depguard 规则 `service-no-errcode` 会拒绝，换协议（gRPC 等）时只需改 `internal/http/errors.go` 的映射表。
- `domainerr.Code` 按模块扩展；带自定义文案的变体（如「账号不存在」「渠道不可用」）在 handler 层映射成独立 `errcode`（含 MsgID），wire 行为由 `internal/http/errors_test.go` 全量锁定（9 个通用码 + 12 个专用码）。
- 5xx 由 `failDomain` 统一补 `LogInternal`；4xx 不重复记日志，避免日志放大。

`pkg/errcode/errcode.go` 定义对外错误码：

```go
type Error struct {
    Code       int    // 业务错误码
    MsgID      string // i18n 消息 ID
    HTTPStatus int    // HTTP 状态码
}

// 错误码分段
//   0      = 成功
//   1xxxx  = 认证/权限
//   2xxxx  = 请求参数
//   3xxxx  = 业务资源
//   5xxxx  = 服务器内部
```

### 1.6 LogSupport 共享日志能力

`internal/service/logging.go` 提供日志基础设施：

```go
type LogSupport struct {
    Logger *zap.Logger
}

// ctx 里的 span 有效时自动追加 trace_id/span_id，日志与追踪可互跳。
func (l *LogSupport) LogInternal(ctx context.Context, op string, err error, fields ...zap.Field) {
    if l.Logger != nil && err != nil {
        fields = append(fields, zap.Error(err))
        l.Logger.Error(op, fields...)
    }
}

// 标准化日志字段
func UserIDField(userID string) zap.Field {
    if userID == "" { return zap.Skip() }  // 空值不记录
    return zap.String("user_id", userID)
}
```

各 Service 匿名嵌入 `LogSupport`，直接调用 `s.LogInternal(ctx, "op", err, baseservice.UserIDField(uid))`。

### 1.7 Store 模式与事务

`internal/repo/bunstore` 是 Repo 层的统一实现（PostgreSQL 与 MySQL 都走 bun，T3-7 起不再有手写实现）。`Store` 持有句柄与方言策略，方言差异全部收在 `dialect_*.go`，共享文件没有引擎条件分支：

```go
type Store struct {
    db  *bun.DB  // 只有 New 拥有并关闭句柄；NewBorrowed 供测试双跑
    idb bun.IDB  // 事务外是 *bun.DB，事务内是 bun.Tx
    d   Dialect  // 错误映射、事务选项/重试、updated_at 表达式、LIKE 算子
}

func (s *Store) Users() repo.UserRepo  { return &userRepo{db: s.db, idb: s.idb, tx: s.tx, d: s.d} }
func (s *Store) Todos() repo.TodoRepo  { return &todoRepo{idb: s.idb, d: s.d} }
```

上层 Service 只依赖 `repo.UserRepo` 接口，不碰 bun。事务包装同样交给方言策略：

```go
func (s *Store) WithUserOAuthTx(ctx context.Context, fn func(repo.UserRepo, repo.OAuthRepo) error) error {
    return s.d.runTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
        txStore := &Store{db: s.db, idb: tx, tx: true, d: s.d}
        return fn(txStore.Users(), txStore.OAuth())
    })
}
```

写入统一规则（[ADR 0002](adr/0002-bun-step3-4-boundaries.md) 决策 3）：客户端 UUID + 显式列 + `Exec` 后按 id 回查，不用 `RETURNING`；普通 UPDATE 以回查判存在（no-op 也返回行），只有 CAS/DELETE 用 `RowsAffected`。

业务使用示例（OAuth 注册需要原子操作）：

```go
// 创建用户 + 绑定 OAuth 必须在同一事务
s.oauthTx.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
    user, _ := users.Create(ctx, &repo.CreateUserParams{...})
    oauth.CreateOAuth(ctx, user.ID, "wechat", openID)
    return nil
})
```

### 1.8 Provider 路由模式

脚手架有两个典型的多服务道路由抽象，值得学习：

**验证码下发器** (`internal/sender/sender.go`)：

```go
// Provider 接口：单个下发商
type Provider interface {
    Name() string
    Supports(ch Channel) bool  // sms / email
    Send(ctx context.Context, msg Message) error
}

// Router：同渠道多 Provider 顺序故障转移
func (r *Router) Send(ctx context.Context, msg Message) error {
    providers := r.byChannel[msg.Channel]  // 按渠道查 Provider 列表
    for _, p := range providers {
        if err := p.Send(ctx, msg); err != nil {
            r.logger.Warn("send failed, trying next", ...)  // 记录日志，继续下一个
            continue
        }
        return nil  // 成功即返回
    }
    return fmt.Errorf("all providers failed")
}
```

装配逻辑（`app.go`）：有 SMTP 用 SMTP，没有就用 Mock，**同一渠道可注册多个做故障转移**。

**OAuth 校验器** (`internal/oauth/oauth.go`)：同样的模式——Provider 接口 + Router 按平台名路由 + dev_mode 快捷方式。

### 1.9 构建信息注入

`internal/buildinfo/buildinfo.go` 通过 ldflags 在编译时注入：

```go
package buildinfo

var (
    Version   = "unknown"
    Commit    = "unknown"
    BuildTime = "unknown"
)
```

`main.go` 启动时打印版本信息：

```go
logger.Info("配置加载完成",
    zap.String("version", buildinfo.Version),
    zap.String("commit", buildinfo.Commit),
    zap.String("build_time", buildinfo.BuildTime),
)
```

`/health` 接口也返回版本，运维随时可查：

```bash
curl http://localhost:8080/health
# {"data":{"status":"ok","version":"v1.0.0","commit":"abc1234","build_time":"2026-..."}}
```

---

## 2. 配置系统

### 2.1 四层配置合并

`internal/config/config.go` 使用 Viper 实现四层配置加载：

```
优先级（高 → 低）：
  1. 系统环境变量          ← 部署平台注入，最高优先
  2. config/local.yaml     ← 本地私有（gitignore），不提交
  3. config/{env}.yaml     ← 环境专用（development.yaml / production.yaml）
  4. config/base.yaml      ← 全局默认值，提交到 git
```

```go
func loadViper() *viper.Viper {
    v := viper.New()
    v.SetConfigName("base")          // 读 base.yaml
    v.ReadInConfig()
    mergeConfig(v, configPath, env)  // 合并 {env}.yaml
    mergeConfig(v, configPath, "local") // 合并 local.yaml
    v.AutomaticEnv()                 // 环境变量覆盖
    bindEnvs(v)                      // 显式绑定（兼容 .env 变量名）
    return v
}
```

**环境变量映射**通过 `bindEnvs` 显式声明，支持点路径自动转换：

```go
bindings := map[string]string{
    "jwt.secret":    "JWT_SECRET",
    "database.url":  "DATABASE_URL",
    "log.level":     "LOG_LEVEL",
    // ... 60+ 个配置项
}
```

**设计要点**：
- `local.yaml` 加入 `.gitignore`，本地开发可以在这里覆盖敏感值
- `DATABASE_URL` / `REDIS_URL` 为空时自动从分项（host/port/user）拼接
- `bindEnvs` 兼容 `.env` 文件的变量名风格（大写 + 下划线）

### 2.2 启动时配置校验

`main.go` 在启动时调用 `cfg.Validate()` 做安全检查：

```go
func (c *Config) Validate() error {
    // 基础检查
    if c.ServerAddr == ""              { return errors.New("...") }
    if c.DatabaseURL == ""             { return errors.New("...") }

    // 生产环境专项检查
    if c.IsProd() {
        if c.JWTSecret == "dev-secret-change-in-production" {
            return errors.New("production 必须设置安全的 JWT_SECRET")
        }
        if c.AuthMockCodeEnabled {
            return errors.New("production 不能启用 mock 验证码")
        }
        if c.OAuthDevMode {
            return errors.New("production 不能启用 OAuth dev mode")
        }
    }
    // ...
}
```

**意义**：避免带着开发环境的不安全配置上生产。tracing 同样在启动期校验：`sample_ratio` 必须在 `(0,1]`（拒绝 0 与 NaN）、endpoint 必须是合法的 `host:port` 或 `http(s)` URL，否则直接启动失败，而不是运行期静默丢 span。

### 2.3 统一响应协议

`pkg/resp/response.go` 定义统一响应格式：

```json
{
    "code":       0,
    "message":    "成功",
    "data":       { ... },
    "request_id": "a1b2c3..."
}
```

四个辅助函数覆盖所有场景：

```go
resp.OK(c, data)                          // 成功，200
resp.Fail(c, errcode.ErrNotFound)         // 业务错误，i18n 翻译消息（errcode 只由 handler/中间件构造）
resp.FailWithMessage(c, err, "自定义")    // 带文本消息，不走 i18n
resp.FailWithValidation(c, fields)        // 校验失败，返回字段级错误
```

### 2.4 请求绑定与校验

`pkg/request/bind.go` 封装 Gin 的绑定 + go-playground/validator：

```go
// Handler 中
var req struct {
    Title  string  `json:"title" binding:"required,max=200"`
    Amount float64 `json:"amount" binding:"required,gt=0"`
}
if !request.Bind(c, &req) {
    return  // 已自动写入校验错误响应
}
```

校验失败时自动返回结构化错误：

```json
{
    "code": 20002,
    "message": "参数校验失败",
    "data": { "fields": { "title": "title 是必填字段" } }
}
```

支持三种绑定方式：`Bind`（JSON）、`BindQuery`（Query 参数）、`BindURI`（路径参数）。

### 2.5 优雅关闭

`main.go` 实现完整的优雅关闭流程：

```go
// 1. 监听退出信号
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()

// 2. 非阻塞启动 HTTP Server；启动失败通过 channel 通知主 goroutine，
//    避免在 goroutine 内直接 Fatal（os.Exit 会跳过 defer 清理）
serverErr := make(chan error, 1)
go func() {
    if err := a.Server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
        serverErr <- err
    }
}()

// 3. 等待退出信号或 Server 异常退出
var runErr error
select {
case <-ctx.Done():
    logger.Info("收到退出信号，开始优雅停机")
case runErr = <-serverErr:
    logger.Error("服务器异常退出", zap.Error(runErr))
}

// 4. 先排空 HTTP（默认 30s），再按独立预算清理后台任务及连接
shutdownCtx, cancel := context.WithTimeout(context.Background(), max(10*time.Second, cfg.ServerWriteTimeout))
shutdownErr := a.Shutdown(shutdownCtx)
cancel()

// 5. 清理完成后才以非零码退出（os.Exit 跳过 defer，故显式刷日志）
if runErr != nil || shutdownErr != nil {
    _ = logger.Sync()
    os.Exit(1)
}
```

**设计要点**：
- Server 启动失败（如端口被占用）不会静默丢失，而是汇入主流程走完整清理路径
- 绝不在 goroutine 内调用 `Fatal`：它内部是 `os.Exit(1)`，会跳过所有 defer（日志 Sync、连接关闭等）
- 异常退出时先完成清理、刷日志，最后才 `os.Exit(1)`，保证退出码语义正确

---

## 3. 安全体系

### 3.1 JWT 双 Token 机制

**Access Token**：短生命（2h），携带用户 ID + Role + SessionID，用于 API 鉴权。

**Refresh Token**：长生命（7d），用于换取新的 Access Token，每次使用后作废（旋转）。

```go
// 签发时同时生成一对
pair, err := tokenIssuer.IssueTokenPair(userID, role, sessionID)

// 刷新流程
func (s *AuthServiceImpl) Refresh(ctx context.Context, refreshToken string) (*auth.TokenPair, error) {
    // 1. 解析 refresh token 拿到 claims（过期/伪造在这里就被拒掉，不占用黑名单 key）
    claims := s.tokens.ParseRefreshToken(refreshToken)

    // 2. 检查用户是否被禁用
    user := s.users.GetByID(ctx, claims.UserID)
    if user.Status == repo.StatusDisabled {
        return nil, domainerr.New(domainerr.CodeAccountDisabled, "账号已禁用")
    }

    // 3. 校验 session 是否有效
    if !s.sessions.Validate(ctx, claims.UserID, claims.SessionID) {
        return nil, domainerr.New(domainerr.CodeInvalidToken, "刷新令牌无效")
    }

    // 4. SET NX 原子地把旧票写进黑名单：并发重放时只有一个请求能成功，
    //    TTL = 这张票的剩余有效期（不是硬编码 7 天，也不超过 jwt.refresh_ttl）
    ttl, ok := s.blacklistTTL(claims)
    if !s.cache.SetNX(ctx, s.blacklistKey(refreshToken), "1", ttl) {
        return nil, domainerr.New(domainerr.CodeInvalidToken, "刷新令牌已使用")
    }

    // 5. 签发新的 token 对
    return s.tokens.IssueTokenPair(claims.UserID, claims.Role, claims.SessionID)
}
```

**Access Token 用户级吊销**：改密/禁用时写入 `revoke:uid:{uid}` key，Auth 中间件校验时检查。

### 3.2 Session 管理（多设备 / 单设备）

`internal/session/session.go` 实现两种模式；有效性判断统一只看 `session:{sid}` 键（value = canonical userID）：

| 模式 | Redis 索引 | 新登录行为 | 登出行为 |
|------|-----------|-----------|---------|
| 多设备 | `sessions:uid:{uid}` Set（仅用于 `RevokeAll` 枚举） | 创建独立 session | 只吊销当前 |
| 单设备 | `active_session:uid:{uid}` → sid | 踢掉旧 session | 吊销当前 |

```go
// 唯一有效性判据：session:{sid} 存在且 value 与当前 userID 一致。
// sessions:uid 集合只服务于 RevokeAll 枚举，不参与判断——避免「集合被续期 → 过期 sid 复活」。
func (s *Store) Validate(ctx context.Context, userID, sessionID string) bool {
    uid, err := s.rdb.Get(ctx, s.sessionKey(sessionID)).Result()
    if err == nil { return uid == CanonicalUserID(userID) }
    if errors.Is(err, redis.Nil) { return false }
    return s.failOpen // Redis 故障按 auth.redis_fail_open 降级
}
```

refresh token 采用严格轮换：同一 token 二次刷新（含并发落败的一方）视为重放，吊销整族 `sid` 会话
并计入 `auth_refresh_replay_total{result}`；`Auth` 中间件的 `CheckAccess` 会立即拒绝该会话的 access token。
代价与 grace 窗口的取舍见 [session.md](session.md)。

### 3.3 暴力破解防护

`internal/service/auth/service.go` 使用 Lua 脚本原子操作：

```lua
-- loginRecordFailLua：一次 Redis 调用完成递增 + 设 TTL + 达到阈值时锁定
local count = redis.call('INCR', KEYS[1])
if count == 1 then
    redis.call('EXPIRE', KEYS[1], tonumber(ARGV[1]))
end
if count >= tonumber(ARGV[2]) then
    redis.call('SET', KEYS[2], '1', 'EX', tonumber(ARGV[3]))
end
return count
```

参数：5 次失败 / 10 分钟窗口 / 锁定 15 分钟。

**设计要点**：
- **fail-open**：Redis 故障时放行登录，不阻断业务
- **SHA-256 key**：账号标识经哈希后作为 Redis key，不暴露原始手机号/邮箱
- **用户不存在也计数**：不存在的账号同样会触发锁定，429 因此不泄露账号是否存在
- **登录耗时等时**：密码登录的三条失败分支（账号不存在 / 账号无密码 / 密码错误）都恰好执行一次 bcrypt，
  无 hash 的两支用与注册同 cost 的 `dummyPasswordHash` 补齐计算量——否则「查不到」比「密码错」少一次
  cost 10 比较（约 45–100ms），单次请求就能枚举账号（实现见 `backend/internal/service/auth/register.go`
  的 `verifyPassword`）。计数只防爆破，不改变单次耗时

### 3.4 中间件链

```
请求进入
  │
  ├── RequestID           ← 注入 X-Request-Id
  ├── Tracing             ← otelgin：提取 W3C traceparent，按采样率起 span（关闭时 no-op）
  ├── Metrics             ← HTTP 指标采集（可选）
  ├── SecurityHeaders     ← X-Content-Type-Options / X-Frame-Options / HSTS
  ├── I18n                ← 语言解析
  ├── Ginzap              ← 结构化访问日志（request_id + user_id）
  ├── Recovery            ← panic 恢复
  ├── Safe                ← Body 2MB 上限（MaxBytesReader）；Bind 已写响应时只做兜底，不二次写
  ├── CORS                ← 跨域；先于路由级限流，保证 429/503 也带 ACAO，预检 204 不计配额
  │
  └── [路由分组]
        ├── /health, /ready, /metrics ← 不挂载限流
        ├── /api/v1/auth/*            ← PublicRateLimit(IP)（登录/注册/重置密码再叠加 AuthRateLimit）
        ├── /api/v1/user/*            ← Auth + RateLimitByUser
        └── /api/v1/admin/*           ← Auth + RateLimitByUser + RequireRoleDB(admin)
```

**限流分层**（`internal/http/middleware/rate_limit.go` + `internal/http/module.go`）：
- 按路由分组显式选择限流策略，不使用全局路径前缀跳过名单：
  - `/health`、`/ready`、`/metrics` 直接挂在 root 上，不挂任何限流中间件（探针与监控端点不能被 429 或限流层自身的依赖故障干扰）
  - 公开路由分组（如 `/api/v1/auth/*`）显式挂载 `RateLimit(IP)`；其中登录/注册/重置密码额外叠加 `AuthRateLimit(IP)`
  - 已鉴权路由分组（如 `/api/v1/user/*`、`/api/v1/admin/*`、新增 `/api/v1/orders/*`）挂 `Auth + RateLimitByUser(user_id)`，不消费公开 IP 额度，避免同 NAT 误伤
- Redis 不可用时回退到内存 store
- store 报错时返回统一 JSON 信封 `503 / code 50002`：limiter 库默认的 `OnError` 会 panic，被 Recovery 兜成"500 + 空 body"，客户端无法解析（见 `WithErrorHandler`）

---

## 4. 测试策略

### 4.1 四层测试架构

```
┌─────────────────────────────────────────────────────┐
│  E2E 测试 (e2e/)                                      │  真实 PG/MySQL + Redis 容器
│  测试完整 HTTP 请求链路：注册→登录→CRUD→登出             │  整个 app.New() 启动
├─────────────────────────────────────────────────────┤
│  Handler 集成测试 (internal/http/*_test.go)            │  fake service + httptest
│  测试路由、中间件、请求绑定、响应格式                    │  不启动真实服务
├─────────────────────────────────────────────────────┤
│  仓库集成测试 (internal/repo/conformance/)             │  testcontainers 真实 PG/MySQL
│  测试 SQL 正确性、事务、约束冲突                        │  直接操作 DB
├─────────────────────────────────────────────────────┤
│  单元测试 (service/*_test.go 等)                       │  fake repo + miniredis
│  测试业务逻辑：输入验证、错误处理、边界条件              │  无外部依赖
└─────────────────────────────────────────────────────┘
```

四层之外还有两类横向保障：
- **契约测试**（§5.2）在 Handler 集成测试之上再加一层「文档 ↔ DTO」校验，改字段/约束而漏改文档会直接失败；
- **脚手架回归**（`internal/scaffold`）在临时仓库副本上真跑 `make new-module NAME=order`，验证生成的竖切片可编译、可测、接线完整。

### 4.2 单元测试：Fake Repo 模式

`internal/testutil/fake_user_repo.go` 提供共享的 fake 实现：

```go
type FakeUserRepo struct {
    Users   map[uuid.UUID]*repo.User
    Created []*repo.User
}

func (r *FakeUserRepo) GetByPhone(_ context.Context, phone string) (*repo.User, error) {
    for _, u := range r.Users {
        if u.Phone != nil && *u.Phone == phone {
            return u, nil
        }
    }
    return nil, repo.ErrNotFound
}

func (r *FakeUserRepo) UpdatePassword(_ context.Context, id uuid.UUID, hash string) (*repo.User, error) {
    u, ok := r.Users[id]
    if !ok { return nil, repo.ErrNotFound }
    u.PasswordHash = &hash  // 真正修改数据，测试可以验证副作用
    return u, nil
}
```

Service 测试中直接注入 fake：

```go
func TestChangePassword_Success(t *testing.T) {
    fake := testutil.NewFakeUserRepo()
    // 预设数据
    fake.Users[uid] = &repo.User{
        ID:           uid,
        PasswordHash: strPtr("$2a$10$oldHash"),
    }

    svc := userservice.New(fake, userservice.WithLogger(zap.NewNop()))
    err := svc.ChangePassword(ctx, uid.String(), &userservice.ChangePasswordInput{
        OldPassword: "old",
        NewPassword: "new",
    })

    if err != nil { t.Fatalf("expected nil, got %v", err) }
    // 验证密码已被更新
    if *fake.Users[uid].PasswordHash == "$2a$10$oldHash" {
        t.Fatal("password should have been updated")
    }
}
```

### 4.3 集成测试：testcontainers

`internal/testutil/integration/containers.go` 封装容器启动：

```go
func StartPostgres(ctx context.Context) (*Postgres, error) {
    container, err := postgres.Run(ctx, "postgres:16-alpine",
        postgres.WithDatabase("app_e2e"),
        postgres.WithUsername("test"),
        postgres.WithPassword("test"),
        testcontainers.WithWaitStrategy(
            wait.ForLog("database system is ready to accept connections").
                WithOccurrence(2).       // PG 启动时打印两次
                WithStartupTimeout(90 * time.Second),
        ),
    )
    // ...
    // 启动后自动执行 migrations
    ApplyMigrations(ctx, pool)
    return &Postgres{DSN: dsn, Pool: pool, container: container}, nil
}
```

仓库集成测试：

```go
//go:build integration

func TestUserRepo_CreateAndGet(t *testing.T) {
    ctx := context.Background()
    pgEnv := integration.MustStartPostgres(ctx, t)
    defer pgEnv.Close(ctx)

    repo := pg.NewStore(pgEnv.Pool).Users()
    // 直接测试真实 SQL
    user, err := repo.Create(ctx, &repo.CreateUserParams{
        Nickname: "test",
    })
    // ...
}
```

### 4.4 E2E 测试：全链路

`e2e/main_test.go` 启动完整的 `app.New()`（数据库由 `E2E_DB_DRIVER` 选择，默认 postgres）：

```go
func TestMain(m *testing.M) {
    // 按 E2E_DB_DRIVER 启动真实数据库容器（postgres / mysql）+ Redis 容器
    driver := os.Getenv("E2E_DB_DRIVER")
    // postgres: integration.StartPostgres(ctx).DSN
    // mysql:    integration.StartMySQL(ctx).DSN（已归一化 parseTime/loc/time_zone）
    redisEnv, _ := integration.StartRedis(ctx)

    // 用 app.New() 构建完整应用（与生产一致）
    cfg := testConfig(driver, databaseURL, redisEnv.URL)
    a, _ := app.New(ctx, cfg, zap.NewNop())
    e2eRouter = a.Router

    code := m.Run()

    a.Close()
    closeDB(ctx)
    redisEnv.Close(ctx)
    os.Exit(code)
}
```

本地运行：`make test-e2e`（默认 PostgreSQL）或 `E2E_DB_DRIVER=mysql make test-e2e`（MySQL），两者都需要本机 Docker。CI 上 PG 走 integration job 的 e2e step，MySQL 走独立 `E2E (MySQL)` job。

E2E 测试用 `httptest` 发送真实 HTTP 请求：

```go
func TestAuthRegisterLoginProfile(t *testing.T) {
    // 注册：密码注册也要带上一次性验证码（开发配置里 mock code 固定为 123456）
    w, body := doJSON(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
        "grant_type": "password",
        "phone":      uniquePhone(),
        "code":       "123456",
        "password":   "Str0ng!Pass",
    })

    // 登录
    w, body = doJSON(t, http.MethodPost, "/api/v1/auth/login", ...)

    // 查 profile（带 Bearer token）
    w, body = doJSON(t, http.MethodGet, "/api/v1/user/profile", nil,
        bearer(loginData.Tokens.AccessToken)...)

    // 验证返回的 role 和 phone
    if profile.Role != repo.RoleUser { t.Fatal(...) }
}
```

### 4.5 Handler 集成测试：Fake Service

`internal/http/fakes_test.go` 定义三个 fake service，通过可选函数字段覆写行为：

```go
type fakeAuthService struct {
    onLogin    func(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error)
    onRegister func(ctx context.Context, in *authservice.RegisterInput) (*auth.LoginResult, error)
    // ... 更多可选字段
}

func (f *fakeAuthService) Login(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResult, error) {
    if f.onLogin != nil {
        return f.onLogin(ctx, req)  // 测试可覆写
    }
    return &auth.LoginResult{...}, nil  // 默认返回合理值
}
```

编译时接口校验：

```go
var _ Service = (*fakeAuthService)(nil)
```

测试中只需关注异常路径（service 返回领域错误，handler 负责映射成 HTTP 码）：

```go
func TestLogin_AccountLocked(t *testing.T) {
    ts := &testServer{
        auth: &fakeAuthService{
            onLogin: func(...) {
                return nil, domainerr.New(domainerr.CodeAccountLocked, "账号已锁定")
            },
        },
    }
    // 发请求，验证返回 429
}
```

---

## 5. CI 流水线与契约校验

### 5.1 CI 并行 Job

`.github/workflows/ci.yml`：

```yaml
jobs:
  shellcheck:    # 所有跟踪的 .sh 脚本
  actionlint:    # 工作流与内联 ShellCheck
  lint:          # make docs-check + golangci-lint v2.15.0（含 depguard 分层规则；需随 go1.26 构建）
  vuln:          # govulncheck 依赖漏洞扫描
  integration:   # PG/MySQL conformance、repo factory、dbparity、app 启动链、E2E(PG)
  backend:       # OpenAPI 契约 + go test -race + coverage + build
  docker:        # 镜像构建与冒烟
  e2e-mysql:     # 同一套 e2e 二进制经 E2E_DB_DRIVER=mysql 切到 MySQL 容器
```

八个 Job 互不依赖，**并行执行**，任何一个失败即整体失败。另有 `Migrations` workflow 按路径触发，负责迁移回放、升级路径与声明式 schema 漂移检查（见 §8.1）。

`backend` 作业复用单测生成的 `coverage.out`，按[整体与核心包门槛](architecture.md#工程化命令)分别检查。运行 `make cover` 即可在本地复现。`bunstore` 无容器测试通过 `database/sql` 测试驱动记录 Bun 实际生成的 PostgreSQL / MySQL 语句，并用预设结果验证扫描、错误映射和受影响行数处理；真实 SQL 执行、事务和行锁仍由双库集成测试验证。

使用 Setup Go 的 Job 都会在它之后跑一次 `.github/scripts/check-go-toolchain.sh`：
`actions/setup-go` v6 起会无条件 `export GOTOOLCHAIN=local`（只跑 runner 装的那份 Go），
这会让 workflow 级 `GOTOOLCHAIN=go<补丁>+auto` 的「不低于该补丁版」保证失效——而且实测
Setup Go 之后连 `${{ env.GOTOOLCHAIN }}` 都取到 `local`，workflow 级 `env` 已被 `GITHUB_ENV` 盖掉。
所以脚本从 `backend/go.mod` 的 `toolchain` 行取钉扎（不受运行时环境变量影响），写回
`$GITHUB_ENV`，再按钉扎量一次 `go env GOVERSION`，低于下限就红。

### 5.2 OpenAPI 契约校验

契约测试分两层，均在 `make openapi-check`（CI `backend` job）中执行。

**第一层：路由 ↔ 文档操作集**，`internal/openapi/` 包实现"路由 vs 文档"双向对比：

```go
// 从 openapi.yaml 提取操作列表
doc, _ := openapi.LoadDocument("docs/api/openapi.yaml")
docOps := openapi.OperationsFromDocument(doc)

// 从 Gin 路由表提取操作列表
routerOps := openapi.OperationsFromRoutes(gin.Routes(),
    []string{"/metrics"},  // 排除 Prometheus 端点
    nil,
)

// 双向对比
onlyDoc, onlyRouter := openapi.CompareOperations(docOps, routerOps)
if len(onlyDoc) > 0 {
    // 文档中有但路由没有 → 文档过时
    t.Errorf("operations in openapi.yaml but missing in router:\n  %s", ...)
}
if len(onlyRouter) > 0 {
    // 路由中有但文档没有 → 文档遗漏
    t.Errorf("router operations missing in openapi.yaml:\n  %s", ...)
}
```

**第二层：字段级 schema 契约**（`internal/http/openapi_schema_test.go`）：

- `TestOpenAPIDocumentStructure`：文档结构自检——每个响应都声明 `application/json` schema 且包在 `UnifiedResponse` 信封（`$ref` 或 `allOf` 的 data 分支），`requestBody` 必填且带 JSON schema，路径模板 `{param}` 都有必填 `string` 路径参数声明，`UnifiedResponse` 字段与 `resp.Response` 对齐。
- `TestOpenAPISchemaMatchesHandlers`：按操作用例表逐条核对——
  - **请求**：requestBody schema 与 handler 绑定的 DTO（`json` / `binding` tag）双向比对属性名、`required` ↔ `binding:"required"`、`oneof=` ↔ `enum`（集合相等）与字段类型映射；`binding` 中的 `min=`/`max=`/`len=` 必须在 `minLength`/`maxLength` 上一致。每条样例 payload 先过 schema 校验，再打到真实路由（fake service），断言 HTTP 200 + `code=0` 且响应 JSON 满足文档 schema。
  - **响应**：200 响应的 `data` schema 与 handler 返回的 Go 类型递归比对（属性名、非 `omitempty` 字段 ↔ `required`、类型、数组元素）；`data: null` 的端点显式断言，且 schema 不得声明 data 结构。
  - **覆盖对账**：文档中的每个操作必须出现在用例表，表里也不能有文档外的操作。
- **查询参数**：用例声明的参数名 ↔ 文档 `parameters` ↔ 样例 query 串三方对账；`page/page_size` 的 `minimum/maximum/default` 钉到 `pkg/pagination` 常量，`status` 的 enum 钉到 `repo` 状态常量；另用真实路由断言 `page=0` 回落默认、`page=10001`/`page_size=1000` 被钳制。
- **响应枚举**：递归收集响应组件中的 enum 并与 `repo` 常量比对，文档新增未登记枚举即失败。
- **匿名嵌入**：DTO 出现匿名嵌入字段直接失败，避免契约按扁平字段核对时静默漏检。

CI 中作为 `backend` job 的一个步骤运行：

```yaml
- name: Verify OpenAPI contract
  run: go test -run 'Test(OpenAPI|LoadDocument)' ./internal/openapi/... ./internal/http/...
```

**效果**：新增/删除接口忘了同步 `openapi.yaml`；改了 DTO 的 `json` tag、`binding` 规则或响应结构而文档没跟上；响应字段加了却没进 schema——CI 直接失败。

---

## 6. 容器化部署

### 6.1 Dockerfile 多阶段构建

```dockerfile
# ── Builder 阶段 ──
FROM golang:alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./

# 从 go.mod 自动提取 Go 版本，避免手动同步
RUN GO_VERSION=$(awk '/^go /{print $2}' go.mod) \
    && GOTOOLCHAIN=go${GO_VERSION}+auto go mod download

COPY . .

# 构建信息注入 + 去符号 + 裁剪
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w \
        -X backend/internal/buildinfo.Version=${VERSION} \
        -X backend/internal/buildinfo.Commit=${COMMIT} \
        -X backend/internal/buildinfo.BuildTime=${build_time}" \
    -o /out/app-api .

# ── Runtime 阶段 ──
FROM alpine:3.22 AS runtime

RUN addgroup -S app && adduser -S -G app app
COPY --from=builder /out/app-api /app/app-api
COPY config /app/config

USER app  # 非 root 运行
HEALTHCHECK CMD wget -qO- http://127.0.0.1:8080/health >/dev/null || exit 1
```

**关键点**：
- `CGO_ENABLED=0`：纯静态链接，alpine 也能跑
- `-trimpath`：去掉编译路径，安全 + 可重现
- `-s -w`：去符号表 + DWARF，缩小镜像体积
- `GOTOOLCHAIN=go${GO_VERSION}+auto`：按 go.mod 声明的版本自动切换/下载工具链。go.mod 的 `go` 行是语言/依赖下限（`golang.org/x/net ≥ v0.60.0` 要求 go 1.26），`toolchain` 行钉扎期望的精确补丁版（具体值以 `backend/go.mod` 为准）。CI **不再**声明 workflow 级 `GOTOOLCHAIN`：由 `.github/scripts/check-go-toolchain.sh` 从 `toolchain` 行读取钉扎、写回 `GITHUB_ENV` 后再实测 `go env GOVERSION`，偏低即失败；若 workflow 里重新声明同名变量，脚本会直接报错，避免出现第二份可漂移的来源。`+auto` 只在需要时向上切换，不会把已装的更新工具链降级。之所以必须跟到 1.26 线：2026-11 一批 net/http、net/textproto、crypto/tls、crypto/x509 漏洞只在 go1.26.9+ 修复，1.25 线已无对应补丁，钉在 1.25 会让 `make vuln`/CI 长期红。注意若本机 `go env GOSUMDB` 为 `off`，自动下载工具链会报 `checksum database disabled by GOSUMDB=off`，需 `go env -w GOSUMDB=sum.golang.org` 或直接安装 Go 1.26+

### 6.2 K8s 部署模板

`deploy/k8s/api-deployment.yaml` 核心设计：

```yaml
spec:
  replicas: 2
  strategy:
    rollingUpdate:
      maxSurge: 1          # 最多多一个 Pod
      maxUnavailable: 0    # 滚动更新时零停机

  containers:
    - name: api
      livenessProbe:       # 存活探针
        httpGet:
          path: /health    # 不查 PG/Redis，避免依赖故障误重启
          port: http
        initialDelaySeconds: 10
        periodSeconds: 30

      readinessProbe:      # 就绪探针
        httpGet:
          path: /ready     # PG + Redis 均可用才接流量
          port: http
        periodSeconds: 10

      resources:
        requests: { cpu: 100m, memory: 128Mi }
        limits:   { cpu: 500m, memory: 512Mi }

      securityContext:
        allowPrivilegeEscalation: false
        runAsNonRoot: true
```

**探针分离的意义**：
- **liveness** 问"进程还活着吗？" → 只要进程能响应 HTTP 就算活
- **readiness** 问“能接流量吗？” → PG/Redis 连不通就不接，让 kubelet 从 Service 摘掉该 Pod

### 6.3 docker-compose 编排

`docker-compose.yml` 使用 `depends_on` + healthcheck + profiles 实现全栈启动：

```yaml
services:
  postgres:
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres"]

  migrate:
    profiles: ["full"]   # 普通 compose-up 不启动
    depends_on:
      postgres: { condition: service_healthy }
    command: ["-path", "/migrations", "-database", "...", "up"]

  api:
    profiles: ["full"]
    depends_on:
      postgres:  { condition: service_healthy }
      redis:     { condition: service_healthy }
      migrate:   { condition: service_completed_successfully }
```

启动顺序保证：PG/Redis 健康 → migrate 完成 → API 启动。profiles 机制让日常开发只用 `compose-up` 起 PG+Redis，API 在本地 `make run`。

---

## 7. 可观测性

### 7.1 Prometheus 指标

`internal/metrics/metrics.go` 使用独立 Registry（不污染全局）：

```go
reg := prometheus.NewRegistry()
reg.MustRegister(
    collectors.NewGoCollector(),         // goroutine/GC/FD
    collectors.NewProcessCollector(...), // 进程级指标
)

// 业务指标
m.reqTotal    = prometheus.NewCounterVec(...)    // http_requests_total
m.reqDuration = prometheus.NewHistogramVec(...)  // http_request_duration_seconds
m.inFlight    = prometheus.NewGauge(...)         // http_requests_in_flight
```

**label 用路由模板**（`c.FullPath()`）而非真实路径，避免 label 基数爆炸：

```go
route := c.FullPath()  // "/api/v1/user/todos/:id" 而非 "/api/v1/user/todos/123"
if route == "" { route = "unmatched" }
m.reqTotal.WithLabelValues(c.Request.Method, route, status).Inc()
```

**连接池指标**通过自定义 `prometheus.Collector` 采集。两种驱动都由 bunstore 持有单一 `*sql.DB`
（PG/MySQL），统一走 `database_sql_*`，注册时带常量 `impl="bun"` label 并靠连接池采集区分实际引擎：

```go
// sqldb_collector.go
type sqlDBCollector struct {
    db *sql.DB
    // open / maxOpen / inUse / idle / waitCount / waitDuration 各一个 Desc
}

func (c *sqlDBCollector) Collect(ch chan<- prometheus.Metric) {
    stat := c.db.Stats()
    ch <- prometheus.MustNewConstMetric(c.inUse, prometheus.GaugeValue, float64(stat.InUse))
    // ... 空闲连接、最大连接、等待次数/时长等
}
```

### 7.2 结构化日志

**访问日志字段注入**（`internal/http/middleware/access_log_fields.go`）：

```go
func AccessLogFields(c *gin.Context) []zapcore.Field {
    fields := []zapcore.Field{
        zap.String("request_id", requestid.Get(c)),
    }
    if raw, ok := c.Get(ContextKeyUserID); ok {
        if uid, ok := raw.(string); ok && uid != "" {
            fields = append(fields, zap.String("user_id", uid))
        }
    }
    // 启用追踪时（Tracing 中间件在 ginzap 之前）追加 span 关联
    if sc := trace.SpanContextFromContext(c.Request.Context()); sc.IsValid() {
        fields = append(fields, zap.String("trace_id", sc.TraceID().String()), zap.String("span_id", sc.SpanID().String()))
    }
    return fields
}
```

通过 `GinzapWithConfig.Context` 注入，每条访问日志自动带 `request_id` + `user_id`（启用追踪时再加 `trace_id`/`span_id`）。

**Service 层日志**使用 `UserIDField` helper 确保 `user_id` 字段与访问日志一致，`LogInternal(ctx, ...)` 会从 ctx 的 span 追加追踪字段：

```go
s.LogInternal(ctx, "ChangePassword update password", err,
    baseservice.UserIDField(userID),  // 空值自动省略
)
```

**排障链路**：响应中的 `request_id` → 日志检索 → `user_id` 关联；接入 tracing 后可直接用日志里的 `trace_id` 跳到对应 trace。

### 7.3 分布式追踪（OpenTelemetry）

- 装配集中在 `internal/telemetry`：`telemetry.Setup` 负责 provider、OTLP/HTTP 导出器与 W3C `TraceContext` 传播器；`TRACING_ENABLED=false` 时完全不改动全局状态，中间件为 nil、适配器 no-op。
- 三个接入点：`otelgin`（HTTP server span）、bun 的 otel hook（SQL span，默认只记占位符 SQL）、`redisotel`（Redis span，显式关闭 `db.statement`，避免命令实参进 span）。
- 采样与配置：`TRACING_SAMPLE_RATIO` 走父子一致的比例采样；`sample_ratio` 不在 `(0,1]`（含 NaN）、endpoint 格式错误都在启动期失败。
- 关联：访问日志与 `LogInternal` 自动带 `trace_id`/`span_id`；响应体/响应头不额外暴露追踪信息。
- 关闭：`App.Close` 先停 HTTP，再关 Store/Redis，最后最多 5s flush 未导出的 span；启动中途失败用 2s 预算兜底。
- 机制细节、配置项与采集侧要求见 [tracing.md](tracing.md)。

---

## 8. 实战：新增业务模块（`make new-module`）

以订单模块为例，首选脚手架一步生成竖切片：

```bash
make new-module NAME=order
```

脚本（`scripts/new-module.sh` → `scripts/new_module.py`，需要 `python3`、`gofmt` 与 Go 工具链）先校验名称并做冲突预检：只接受小写字母数字单词，Go 关键字、保留名（`auth`/`user`/`todo`/`admin`）、已存在的表名（含把模块名写成复数的笔误）、service 目录或生成标记不唯一都会直接失败且不改动仓库。校验通过后按「模板渲染 → 按独立 scaffold 标记插入 → gofmt → `go build ./...` → 目标包 `go test` → `go vet -tags=integration`」流程落盘并自检。

模板字段当前是占位示例（`title` / `done`）；按领域修改结构、校验、文案与测试即可。生成的竖切片如下（`<name>` = `order`，`<plural>` = `orders`）：

| 层 | 生成文件 | 自动接线 |
|----|----------|----------|
| 迁移 / 声明 | `backend/migrations/<next>_<plural>.{up,down}.sql`、`backend/migrations/mysql/<next>_<plural>.{up,down}.sql`、`backend/schema/{postgres,mysql}.sql` | 两引擎结构同构，供 dbparity 与 `make schema-drift` 校验 |
| Repo 接口 | `internal/repo/<name>_repo.go`、实体追加到 `internal/repo/types.go` | `repo.Storage` 新增 `<Plural>() <Name>Repo`；`constraints_test.go` 的冻结方法集同步更新 |
| Repo 实现 | `internal/repo/bunstore/<name>_repo.go` 和 `<name>_repo_test.go`、模型追加到 `bunstore/models.go` | `Store` 新增访问器 |
| Service | `internal/service/<name>/service.go` 与 `service_test.go` | — |
| HTTP | `internal/http/user_<name>.go`、`user_<name>_test.go` | `module.go` 新增 `<Name>Module`；`app.go` 构造 service 并追加到 `Modules`；测试 fake 与 `testServer` 同步接线 |
| 契约与文档 | `docs/api/openapi.yaml`、`openapi_schema_test.go` | schema/paths、schemaCase 与查询参数约束用例同步追加 |
| 集成 / E2E | `internal/repo/conformance/<plural>.go`、`e2e/<name>_test.go` | conformance `reset`/`Run<Plural>` 与 PG、MySQL 两个 harness 接线 |

### 8.1 数据库：迁移与声明式 schema

- `golang-migrate` 是执行引擎：PG 与 MySQL 各一套迁移目录，序号取当前最大前缀 +1（脚本自动计算）。
- `backend/schema/{postgres,mysql}.sql` 是迁移链在 HEAD 的期望结构，用于 Atlas 漂移检查与增量迁移生成；手工改表时按 [backend/schema/README.md](../backend/schema/README.md) 的「声明 → `make schema-gen`」流程走。
- 已发布的迁移不可修改或删除，只允许新增版本；CI 的 `Migrations` workflow 用基线 tag 与真实 PostgreSQL 升级回放兜底。
- 脚手架自检（gofmt/build/test/vet）**不含** Atlas 回放：新表合并后请确认 `Migrations` job 的 drift 步骤通过（本地可先跑两引擎 `make schema-drift`），这是迁移与声明一致性的最终判据。
- 新表结构必须在 PG 与 MySQL 上保持同构（列类型/可空、主键、索引列与方向、外键与级联），否则 dbparity 门禁会失败；方言差异只经 `bunstore/dialect_*.go` 表达。

### 8.2 Repo：接口与 bunstore 实现

- 接口放在 `internal/repo/<name>_repo.go`，实体放在 `internal/repo/types.go`；只暴露与驱动无关的领域结构。
- 生产实现放 `internal/repo/bunstore/`：bun 只允许出现在 `internal/repo` 层（`constraints_test.go` 强制），迁移仍由 golang-migrate 执行。
- 写路径约定（ADR 0002 决策 3）：Create 由客户端生成 UUID、显式列出写入列、`Exec` 后按 `(id, user_id)` 回查（不用 `RETURNING`）；Update 是 PATCH 语义——入参用 `*string` / `*bool`，只把非 nil 字段放进 SET，未提供的字段保持原值，并始终用方言 `updatedAtExpr()` 推进 `updated_at`；Update/Delete 不存在目标时经 `wrapErr` 映射 `repo.ErrNotFound`；List 按 `created_at DESC, id DESC` 排序且空集返回空切片。
- `ListByUserIDCursor` 先按 `user_id` 限定范围，再通过 `seekCreatedAtID` 增加严格续页条件。索引为 `(user_id, created_at DESC, id DESC)`；PostgreSQL 使用行比较，MySQL 展开为两个范围条件。不执行 `COUNT` 或 `OFFSET`。
- 生成的 conformance 套件覆盖 Create/Get、Update、Delete、跨用户隔离与分页顺序；两套 harness（PG/MySQL）会跑同一组断言，`make test-integration` 需要本机 Docker。

### 8.3 Service：领域错误与日志

- 包名 `<name>service`，接口方法与实现返回 `error`；错误使用 `internal/service/domainerr`（`Code` + 仅供日志的 `Msg`/cause），service 层不得导入 `pkg/errcode`（depguard 规则 `service-no-errcode` 会拒绝）。
- 入参 UUID 用 `baseservice.ParseUUIDError` / `ParseUUIDPairError`；`repo.ErrNotFound` 映射 `domainerr.CodeNotFound`；内部错误 `domainerr.Wrap(CodeInternal, ...)` 并先调用 `s.LogInternal(ctx, "...", err, baseservice.UserIDField(userID), zap.String("<name>_id", id))`。
- 嵌入 `baseservice.LogSupport` 并通过 `WithLogger` 注入 `*zap.Logger`；页码分页使用 `pkg/pagination.Query`、`LimitInt32/OffsetInt32` 与 `pagination.NewList`。
- 游标分页独立挂在 `/cursor`，参数为 `cursor` 和 `limit`。`baseservice.OwnedCursorScope` 将游标绑定到模块和用户；服务多取一条判断是否结束，从最后一条返回记录生成游标，响应为 `pagination.CursorPage[Item]`。详见[接口示例](examples/todo-module.md#游标分页)。

### 8.4 HTTP：Handler、Module 与装配

- Handler 只做绑定 → 调 Service → `resp.OK` / `failDomain`：`mustUserID(c)` 取登录用户，`request.Bind` / `request.BindURI` 校验 DTO（`json` + `binding` 标签与 OpenAPI 约束一致），领域错误统一交给 `failDomain` 映射 HTTP 状态码与文案。

```go
// internal/http/user_order.go（生成模板节选）
var req createOrderReq
if !request.Bind(c, &req) {
    return
}
item, e := h.svc.Create(c.Request.Context(), userID, &orderservice.CreateInput{Title: req.Title})
if e != nil {
    failDomain(c, e)
    return
}
resp.OK(c, item)
```

- 模块在 `internal/http/module.go` 实现 `Module`（`Name()` + `Register(v1)`），持有自己的 service 与路由级中间件并用 `requireAuthedDeps` 校验依赖；生成的用户态路由是 `/api/v1/user/<plural>`（`Auth` + 用户级 `RateLimit`）。管理端模块挂 `/admin` 分组并加 `middleware.RequireRoleDB`。
- `internal/app/app.go` 构造 `<name>service.New(storage.<Plural>(), ...)` 并在 `Deps.Modules` 追加 `<Name>Module`；`router.go` 与 `Deps` 保持与模块数量无关。
- 测试装配：`testServer`/`newTestServices`/`newTestModules`（`router_test.go`、`fakes_test.go`）与 `fake<Name>Service` 同步接线，handler 测试直接复用。

### 8.5 OpenAPI、契约与测试门禁

- `docs/api/openapi.yaml` 增加 `<Name>Item`、`<Name>ListData`、`<Name>CursorData`、`Create<Name>Req`、`Update<Name>Req` 五个 schema 与页码列表/游标列表/创建/详情/更新/删除操作；字段、`required`、`minLength/maxLength`、分页参数约束必须与 DTO 和 `pkg/pagination` 常量一致。
- `openapi_schema_test.go` 同步 schemaCase（请求/响应类型与样例）与查询参数约束用例；`make openapi-check` 会校验路由操作集与 schema 双向一致，漏同步会直接红。
- 生成的测试覆盖：仓储 SQL 断言、service 单测（成功/校验/内部错误分支）、handler 测试、conformance 套件（`make test-integration`）与 E2E happy path（`make test-e2e`）。
- 提交前建议执行 `make lint`（默认与 integration 两种构建标签各扫一遍）、`make test`、`make openapi-check`；本地有数据库时再跑 `make migrate-up`（PG 与 `DB_DRIVER=mysql`）、`make schema-drift`。

> 模板字段只是起点：改完领域字段后，请同步 repo/bunstore/service/handler、OpenAPI、契约测试与 conformance/E2E；不要用同一个 `NAME` 重跑脚本（预检会拒绝覆盖）。脚本的端到端行为由 `backend/internal/scaffold/scaffold_test.go` 在临时副本上执行 `make new-module NAME=order` 验证。

---

## 9. 设计模式速查

本项目中用到的核心设计模式，以及它们解决的问题：

| 模式 | 项目中的应用 | 解决的问题 |
|------|----------------|----------|
| **依赖注入（DI）** | `Deps` 聚合 + `app.New()` 装配 | 层间解耦，Handler 不感知具体实现 |
| **Functional Options** | 每个 Service 的 `WithXxx()` | 可选依赖不影响构造函数签名 |
| **接口隔离** | `repo.UserRepo` / `authservice.Service` | 依赖接口而非具体类型，可替换 fake |
| **Provider + Router** | `sender` 和 `oauth` 包 | 多服务商故障转移，新增服务商不改业务代码 |
| **领域错误** | `domainerr.Code` → `failDomain` | 统一错误格式，业务层不感知 HTTP |
| **Fail-Open** | 暴力破解防护、Session Validate、限流回退 memory | Redis 故障不阻断业务 |
| **嵌入组合** | `LogSupport` 匿名嵌入 | 多个 Service 共享日志能力，零重复 |
| **装饰器** | `zap.Field` helpers（UserIDField 等） | 空值自动省略，避免无效日志 |
| **构建时注入** | `buildinfo` + ldflags | 编译时注入版本，运行时无额外开销 |
| **配置分层** | base → env → local → 环境变量 | 不同环境共享配置，敏感值不提交 |
| **契约测试** | `internal/openapi/` + `internal/http/openapi_schema_test.go` | 路由/操作集 + 字段级 schema 双向校验，防止漂移 |
| **No-op 关闭态** | `telemetry.Setup` 未启用时中间件为 nil、适配器 no-op | 功能开关不侵入业务与测试 |
| **分层测试** | unit → repo → handler → E2E | 从快到慢，从隔离到全链路 |

---

## 附录：关键文件索引

| 能力 | 文件 |
|------|------|
| 入口 + 优雅关闭 | `main.go` |
| 应用装配 | `internal/app/app.go` |
| 配置加载 + 校验 | `internal/config/config.go` |
| 路由构建 | `internal/http/router.go` |
| 依赖聚合 | `internal/http/deps.go` |
| 新模块脚手架 | `scripts/new-module.sh`、`scripts/new_module.py` |
| 统一响应 | `pkg/resp/response.go` |
| 请求绑定 | `pkg/request/bind.go` |
| 错误码 | `pkg/errcode/errcode.go` |
| 领域错误 | `internal/service/domainerr/domainerr.go` |
| 错误映射（handler） | `internal/http/errors.go` |
| 认证服务 | `internal/service/auth/service.go` |
| 会话管理 | `internal/session/session.go` |
| 验证码下发 | `internal/sender/sender.go` |
| OAuth 校验 | `internal/oauth/oauth.go` |
| 构建信息 | `internal/buildinfo/buildinfo.go` |
| Store + 事务 | `internal/repo/bunstore/store.go` |
| 安全头 | `internal/http/middleware/security_headers.go` |
| 限流 | `internal/http/middleware/rate_limit.go` |
| 结构化日志字段 | `internal/http/middleware/access_log_fields.go` |
| Service 日志基础 | `internal/service/logging.go` |
| 指标采集 | `internal/metrics/metrics.go` |
| 追踪装配 | `internal/telemetry/telemetry.go` |
| 迁移与声明式 schema | `backend/migrations/`、`backend/schema/`、`scripts/atlas-drift.sh` |
| 脚手架回归 | `internal/scaffold/scaffold_test.go` |
| testcontainers 工具 | `internal/testutil/integration/containers.go` |
| OpenAPI 契约校验 | `internal/openapi/contract.go`、`internal/http/openapi_schema_test.go` |
| E2E 测试 | `e2e/api_test.go` |
| CI 流水线 | `.github/workflows/ci.yml` |
| Dockerfile | `backend/Dockerfile` |
| docker-compose | `docker-compose.yml` |
| K8s 模板 | `deploy/k8s/` |
| Makefile | `Makefile` |
