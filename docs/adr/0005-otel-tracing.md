# ADR 0005: OTel 分布式追踪接入（traces-only）与装配边界

- 状态：Accepted（2026-12-11；2026-12-15 实施完成，见"实施记录"）
- 日期：2026-12-11
- 相关：[CODE_REVIEW](../archive/CODE_REVIEW.md) §7.4 P2-3、[architecture](../architecture.md)、[ADR 0002](0002-bun-step3-4-boundaries.md)

## 背景

P2-3（[CODE_REVIEW](../archive/CODE_REVIEW.md)）：服务没有分布式追踪。当前只有：

- `request_id` 贯穿访问日志与 service 日志（P2-2 已收口），但它只在单进程内有意义，
  跨 DB/Redis/下游调用无法把耗时归因到同一次请求；
- Prometheus 指标只有聚合视角（QPS/延迟直方图），定位"哪个 SQL/哪条 Redis 命令慢"
  仍靠日志时间戳拼接；
- `go.mod` 里 OTel 只有 `indirect` 依赖（`otelhttp`/`otel`/`otel/trace`），
  没有任何 `TracerProvider`、gin 中间件或 DB/Redis hook 的初始化代码。

本 ADR 只解决 tracing，不改变指标与日志体系，并锁定依赖选择、装配缝、
配置面、失败语义与测试门禁，避免实现期反复试错。

## 已验证事实（2026-12-11，按 module 源码核对）

依赖版本是当日快照，升级时以 `go.mod` 为准；下表的**约束**才是决策依据。

| 依赖 | 选用版本 | 已验证约束 |
|---|---|---|
| `go.opentelemetry.io/otel` | v1.47.0 | 已是 indirect，升级为 direct；2026-12-15 从 v1.41.0 安全升级（GO-2026-6974 等） |
| `go.opentelemetry.io/otel/sdk` | v1.47.0 | 与 core 同版本发布 |
| `.../exporters/otlp/otlptrace/otlptracehttp` | v1.47.0 | `New(ctx, WithEndpoint/WithEndpointURL/WithInsecure)`，无导出器 env 直读被我们覆盖时仍透传 headers 等标准 env |
| `.../contrib/instrumentation/github.com/gin-gonic/gin/otelgin` | v0.63.0 | go.mod 要求 gin **v1.10.1**、otel ≥ v1.38.0；v0.64.x 要求 gin v1.11.0 |
| `github.com/uptrace/bun/extra/bunotel` | v1.3.0 | 与 bun v1.3.0 配套，要求 otel ≥ v1.40.0 |
| `github.com/redis/go-redis/extra/redisotel/v9` | v9.7.3 | 与 go-redis v9.7.3 精确配套，要求 otel ≥ v1.22.0 |

当前 pin 以 `backend/go.mod` 为准；本轮实施按决策 2 将 gin 从 v1.10.0 patch 升至 v1.10.1。

安全升级（2026-12-15）：首次 CI push 的 govulncheck 标出 otel v1.41.0
（GO-2026-6974 / GO-2026-6505 / GO-2026-4985）与传递依赖 grpc v1.79.1
（GO-2026-6348 / GO-2026-6061）。按各条 `Fixed in` 升级：otel 全家桶 → v1.47.0、
grpc → v1.83.2（otlptrace v1.47.0 要求的 ≥ v1.83.2）；otelgin/bunotel/redisotel
版本不变，单测与 lint 两模式仍绿。

关键机制（读 pin 源码确认，不是推测）：

1. **otelgin**：默认取全局 `TracerProvider`/`Propagator`；从请求头提取 W3C
   `traceparent`；span 名为 `METHOD c.FullPath()`（未匹配路由时
   `HTTP <method> route not found`）；记录 `url.path`（**不含 query**）、
   client IP、user agent、状态码与响应大小；`c.Next()` 结束后把 `gin.Context.Errors`
   记为 span error。因此 **`Setup` 必须先于路由构造**。
2. **bunotel.QueryHook**：`BeforeQuery` 开空名 client span，`AfterQuery` 补
   span 名（操作名）与属性；SQL 文本默认是**占位符形式**，只有
   `WithFormattedQueries(true)` 才格式化实参——默认 false，必须保持。挂在
   bun 这一层可同时覆盖 PG 与 MySQL。
3. **redisotel**：公开 API 是 `InstrumentTracing(redis.UniversalClient, ...)`，
   内部按具体类型断言 `*redis.Client` / `*redis.ClusterClient` / `*redis.Ring`，
   不支持的类型返回 error。**默认 `dbStmtEnabled=true`，会把原始命令（含键值实参）
   写入 span**——本项目的 Redis 存验证码、短信正文、refresh token，
   必须 `WithDBStatement(false)`。
4. `bunstore` 在 factory 内创建 `bun.DB`，`store.NewRedis` 返回
   `redis.UniversalClient`（单实例实现为 `*redis.Client`），两处都需要
   由装配层注入 hook。

## 决策

### 1. 范围：只做 traces

- 接入：HTTP server span（gin）、DB client span（bun）、Redis client span、
  日志关联（`trace_id`/`span_id`）。
- 不接入：OTel metrics/logs 导出（Prometheus 与 zap 保持不变）、
  OAuth 出站 HTTP 追踪、SMTP（非 HTTP 协议）、tail sampling、baggage。
  OAuth 出站追踪作为后续独立议题，不在本 ADR 内顺手做。

### 2. 依赖选择

- 采用上表 6 个依赖；gin 从 v1.10.0 **patch 级**升到 v1.10.1（otelgin v0.63.0
  的硬性要求）。不选 otelgin v0.64.x：它会触发 gin minor 升级，与本次
  可观测性改动无关，风险面不值得。
- DB 侧选 bunotel 而不是 CODE_REVIEW 原提的 pgx `QueryTracer`：后者只覆盖 PG，
  MySQL 会漏；bun 是两种驱动的共同缝（ADR 0002 单池单句柄）。
- `otelhttp` 保持 indirect（出站追踪不在范围）。

### 3. 配置面：`tracing.*`

```yaml
tracing:
  enabled: false          # 默认关闭：无 provider、无 goroutine、行为与现状一致
  service_name: studiory-api
  endpoint: localhost:4318
  insecure: true           # host:port 形式时生效；URL 形式由 scheme 决定 TLS
  sample_ratio: 1.0        # ParentBased(TraceIDRatioBased)
```

环境变量（沿用 `envBindings` 单一映射）：

| 配置键 | 环境变量 |
|---|---|
| `tracing.enabled` | `TRACING_ENABLED` |
| `tracing.service_name` | `TRACING_SERVICE_NAME` |
| `tracing.endpoint` | `TRACING_ENDPOINT` |
| `tracing.insecure` | `TRACING_INSECURE` |
| `tracing.sample_ratio` | `TRACING_SAMPLE_RATIO` |

`Config.Validate()` 增加（仅 `enabled=true` 时生效）：

- `endpoint` 非空；
- `service_name` 非空；
- `0 < sample_ratio <= 1`（拒绝 0：开启却全丢样本属于静默漂移；实现取反写法连带拒绝 NaN）。

`endpoint` 支持两种写法：`host:port`（TLS 由 `insecure` 决定）与 `http(s)` URL
（scheme 决定 TLS）。URL 省略路径时补 `/v1/traces`（pinned `otlptracehttp` 对空路径
按 `/` 发送），显式路径原样保留；`host:port` 支持 IPv6 zone（如 `[fe80::1%en0]:4318`，
经 URL 编码为 `%25`）；非法 `host:port`、非 `http(s)` scheme、缺少主机名、
端口越界、携带 userinfo/query/fragment 等由 `internal/telemetry` 的解析器在
导出器创建阶段返回 error → 启动失败。不依赖 `otlptracehttp.WithEndpointURL` 兜底解析：
它对非法 URL 只记全局错误并保留默认 endpoint，会让配置错误静默漂移到 `localhost:4318`。
生产环境最终导出 scheme 为 `http`（`host:port` 且 `insecure=true`，或 URL scheme 为
`http`）时启动打 **Warn**（内网 collector 明文是常见部署，不 fail fast）。OTLP header 认证走导出器标准 env
（如 `OTEL_EXPORTER_OTLP_HEADERS`），该 env 由 SDK 内部读取，
**不在** `envBindings` 契约与 envdocs 门禁内，文档单列说明。

### 4. 传播与采样

- 传播器：仅 W3C `tracecontext`（显式构造 `propagation.TraceContext{}`）。
  不启用 baggage：避免跨服务携带未定界的数据，缩小 PII 面。
- 采样器：`ParentBased(TraceIDRatioBased(sample_ratio))`——尊重上游
  `sampled` 决策，入口按比例采样。
- Resource：`service.name`、`service.version`（`buildinfo.Version`）、
  `deployment.environment.name`（`AppEnv`）、`service.namespace=studiory`。

### 5. 装配与所有权

新增 `internal/telemetry` 包，唯一职责是构造/持有/关闭 provider 和
暴露三个适配器；业务与传输层不直接依赖 OTel SDK：

- `Setup(ctx, Options) (*Telemetry, error)`：构造 exporter → provider →
  安装全局 `TracerProvider`/`Propagator`/`ErrorHandler`。`enabled=false`
  返回零值 `Telemetry`，不触碰全局状态。
- `(t) Enabled() bool`
- `(t) HTTPMiddleware() gin.HandlerFunc`（nil=关闭）
- `(t) TracerProvider() trace.TracerProvider`（nil=关闭；bun 引用只允许出现在
  `internal/repo` 层，见 `internal/repo/constraints_test.go`，因此 bun 的
  QueryHook 由 `factory.Options.TracerProvider` 在 repo 层构造）
- `(t) InstrumentRedis(rdb) error`（关闭时 no-op；类型不支持 → error）
- `(t) Shutdown(ctx) error`（同步 flush，幂等）

装配顺序（`app.New`）：`telemetry.Setup` → `factory.Open`（注入
`Options.TracerProvider`）→ Redis 连接 → `InstrumentRedis` → 路由（注入
`Deps.TracingMiddleware`）。任何一步失败按现有模式关闭已建资源并返回 error。

HTTP 中间件位置：`RequestID` 之后、`Metrics`/`ginzap` 之前。这样访问日志、
service 日志、指标与 handler 都能从 request context 拿到 span。

日志关联（不依赖 telemetry 包）：

- `middleware.AccessLogFields`：span 有效时追加 `trace_id`/`span_id`；
- `service.LogInternal`：从 ctx 的 span 追加同样两个字段。

### 6. 安全与数据最小化

- Redis：`WithDBStatement(false)`——命令与实参（验证码、短信正文、令牌）不进 span。
- DB：保持 bunotel 默认 `WithFormattedQueries(false)`——只记录占位符 SQL，不记录实参。
- 我方不向 span 追加 `user_id` 或业务 PII；用户通过日志的 `trace_id` 关联。
- otelgin 内建的 path/client IP/user agent 属性属于框架默认，文档中标注，
  由部署方决定采样率与后端保留期。

### 7. 生命周期与失败语义

- `enabled=false`：零 provider、零 goroutine、所有适配器为 nil；
  现有测试与运行行为不变。
- `Setup` 失败（导出器构造、endpoint 非法）：启动失败（fail fast），
  不静默降级为无追踪。
- 导出失败：`otel.SetErrorHandler` 路由到 zap `Warn`，BatchSpanProcessor
  丢弃该批，不阻塞请求。
- 关闭：`App.Shutdown` 先停 HTTP Server，再 `telemetry.Shutdown`（5s 预算）
  刷出在途 span，最后关 Store/Redis；`App.Close` 也调用 shutdown（幂等），
  保证测试路径不泄漏 goroutine。flush 失败只记 Warn，不改变退出码。

### 8. 测试门禁

- config：表驱动校验（关闭时无要求；开启时 endpoint/service_name/ratio 边界）。
- telemetry（`tracetest.NewInMemoryExporter`，仅测试内注入）：
  - 关闭时三个适配器均为 nil / no-op；
  - 开启后经 gin 测试路由产生 server span，名称含路由模板，父子关系正确；
  - `Shutdown` 会 flush 已结束的 span 且可重复调用。
- Redis 安全门禁：miniredis + `InstrumentRedis` 执行命令后，span **不得**
  含 `db.statement`（防止未来有人把 `WithDBStatement(true)` 加回来）。
- 日志关联：`AccessLogFields` 与 `LogInternal` 在带 span 的 ctx 下输出
  `trace_id`/`span_id`，无 span 时字段不出现。
- 全量既有测试默认 `tracing.enabled=false` 必须保持绿；lint 两种 tag 模式照跑。
- 不引入 Docker 依赖的追踪测试（本地无 Docker，e2e/integration 不加新门禁）。

## 实施阶段（每阶段一个提交）

1. 本 ADR + 看板同步。
2. 配置面：`tracing.*` 字段、校验、envBindings、`base.yaml`、
   `docs/env-vars.md`、`backend/.env.example`（envdocs 契约同改）。
3. `internal/telemetry` 核心 + 三个适配器 + 单测。
4. 装配：factory `QueryHook` 选项、router 中间件、访问日志/service 日志字段、
   app 生命周期与错误处理 + 单测。
5. 文档：`docs/tracing.md`、logging/metrics/architecture/deploy 交叉引用；
   CI 绿后回填 CODE_REVIEW 证据。

## 实施记录（2026-12-15）

| 阶段 | 提交 | 内容 |
|---|---|---|
| 1 | `5ced102` | 本 ADR + CODE_REVIEW 看板同步 |
| 2 | `6f1eb15` | `tracing.*` 配置面、启动校验、envBindings、`base.yaml`、env 文档 |
| 3 | `914eb50` | `internal/telemetry` 核心 + 适配器 + 单测（含 Redis 无 `db.statement` 门禁）与 go.mod 依赖 |
| 4 | `8d4672a` | 装配：factory `QueryHook` 选项、router 中间件、访问日志/service 日志字段、app 生命周期；ADR 缝文本改为由 factory 构造 bun hook |
| 4 补丁 | `50dc2e6` | 补齐 `8d4672a` 遗漏的 `telemetry.go`/`telemetry_test.go`（该提交单独不可编译，未 amend）并下沉 bun 埋点到 factory 层，telemetry 仅暴露 `TracerProvider()` |
| 5 | `00fc31e` | `docs/tracing.md` 与 logging/metrics/architecture/deploy/configmap/README 交叉引用 |
| 依赖安全升级 | `a068d7e` | 首次 push（`00fc31e`）vuln job 失败：govulncheck 命中 otel v1.41.0 与传递依赖 grpc v1.79.1，升至 otel v1.47.0 / grpc v1.83.2 并同步上方快照表 |
| 复核修复 | `0295afe` | endpoint 格式校验下沉到 `internal/telemetry` 解析器（非法值 `Setup` 返回 error → 启动失败，不再依赖 `WithEndpointURL` 静默兜底）；URL 省略路径补 `/v1/traces`；采样率校验取反写法拒绝 NaN |
| 复核修复 | `00382c7` | ADR gin pin 改为以 `backend/go.mod` 为准（实施时升至 v1.10.1）；`docs/env-vars.md` 的「开启时必填」改为「否」；tracing/env 文档与 `base.yaml`/`.env.example` 注释同步 endpoint/NaN 语义 |
| 复核修复 | `497df0a` | `host:port` 改为直接构造 `url.URL`（IPv6 zone 如 `[fe80::1%en0]:4318` 归一化为 `%25`，保留回解析校验）；生产明文 Warn 按归一化 scheme 判断，`http://` URL 也打 Warn |
| 复核修复 | `0b30a86` | tracing/ADR/env-vars 文档同步 IPv6 zone 端点与生产明文 Warn 语义 |

验证：CI run `49455286386`（head `a068d7e`）六 job 全绿——vuln、backend、lint、
integration、E2E (MySQL)、Docker image；Migrations 因无迁移路径改动未触发。本地
`go build` / `go test` / `golangci-lint`（默认与 `--build-tags=integration`）绿；
另以临时 scratch 测试验证真实 `otlptracehttp` 导出链路（`POST /v1/traces`、
`application/x-protobuf`，`Shutdown` flush 后收到 span 名），验证后已删除。
`app.New` 开启追踪的全链路冒烟本地无 Docker/redis-server 未执行，开启态亦未新增
CI e2e（与上文测试门禁一致）。

复核修复验证（2026-12-15）：`0295afe` 新增 `TestEndpointURL`、`TestSetupRejectsInvalidEndpoint`、
`TestSetupURLWithoutPathPostsToDefaultTracesPath`（真实导出器路径断言）与 NaN 环境变量加载用例；
与 `00382c7` 推送后 CI run `49459076356`（head `00382c7`）六 job 全绿
（vuln、backend、lint、integration、E2E (MySQL)、Docker image；Migrations 未触发）。
第二轮复核修复 `497df0a`（`TestEndpointURL` 增加 IPv6 zone 用例；新增
`TestSetupWarnsOnPlaintextInProduction`）与 `0b30a86` 推送后 CI run `49463257026`
（head `0b30a86`）六 job 全绿。

## 后果

- 收益：一次请求可在追踪后端看到 HTTP → bun(PG/MySQL) → Redis 的完整耗时分解；
  日志与追踪通过 `trace_id` 互跳；PG/MySQL 共用同一 DB 埋点，无双驱动漂移。
- 成本/风险：gin patch 升级；启用后产生额外网络导出（采样率可控）；
  OTLP 后端不可用时只有 Warn 日志，需要部署方对导出失败配置告警。
- 被否方案：pgx `QueryTracer`（漏 MySQL）；otelgin v0.64（gin minor 升级）；
  OTel metrics 桥（与 Prometheus 重复）；默认全量开启（成本不可控）。
