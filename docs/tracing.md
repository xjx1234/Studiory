# 分布式追踪（OpenTelemetry，traces-only）

本服务接入 OpenTelemetry **仅导出 traces**：Prometheus 指标与 zap 日志保持现状，
追踪通过 `trace_id`/`span_id` 与日志互相跳转。边界与取舍见 [ADR 0005](adr/0005-otel-tracing.md)。

## 组成

| 层次 / 组件 | 埋点 | span 名示例 | 说明 |
|---|---|---|---|
| HTTP 入站 | otelgin（gin 中间件） | `GET /api/v1/todos` | 服务端 span；未匹配路由时 `HTTP <method> route not found` |
| PostgreSQL / MySQL | bunotel（bun QueryHook） | 查询操作名 | 两种驱动共用同一埋点（挂在 bun 层）；只记录占位符 SQL |
| Redis | redisotel | 命令名（如 `set`、`mget`） | **不记录命令实参**：验证码、短信正文、令牌不会进入 span |
| OAuth 出站 | `telemetry.OAuthHTTPTransport`（手写脱敏 `RoundTripper`） | `oauth.google GET`、`oauth.wechat GET`、`oauth.apple GET` | **不使用 `otelhttp`**：不记录 `url.full`/query/fragment/userinfo，不向第三方传 `traceparent` |

`request_id` 与 `trace_id` 并存：前者标识单服务内的一次 HTTP 请求（响应体与日志），
后者用于跨 HTTP/DB/Redis 的耗时归因。

## 配置

配置键与环境变量（完整契约见 [env-vars.md](env-vars.md#tracingotel)）：

| YAML 键 | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `tracing.enabled` | `TRACING_ENABLED` | `false` | 关闭时不创建 provider、无额外 goroutine，所有适配器 no-op |
| `tracing.service_name` | `TRACING_SERVICE_NAME` | `studiory-api` | `service.name` 资源属性 |
| `tracing.endpoint` | `TRACING_ENDPOINT` | `localhost:4318` | OTLP/HTTP collector 地址 |
| `tracing.insecure` | `TRACING_INSECURE` | `true` | 仅 `host:port` 形式生效 |
| `tracing.sample_ratio` | `TRACING_SAMPLE_RATIO` | `1.0` | 入口采样率，必须落在 `(0, 1]` |

- **endpoint 两种写法**：`host:port` 时由 `insecure` 决定是否明文；
  `http(s)` URL（如 `https://collector:4318`）时由 scheme 决定 TLS。
  URL 省略路径时自动补 `/v1/traces`，显式路径原样保留；`host:port` 支持 IPv6 zone
  （如 `[fe80::1%en0]:4318`，全量 URL 写法需写成 `%25`）。
- **启动校验**：开启后 endpoint/service_name 不能为空，`sample_ratio` 必须落在
  `(0, 1]`（拒绝 0 与 NaN，避免「开了但永远不产生数据」的静默配置）；
  endpoint 格式非法（非 `host:port` 且无 scheme、非 `http(s)` scheme、缺少主机名、
  端口越界、携带 userinfo/query/fragment 等）在装配阶段直接启动失败。
- **collector 认证**：导出器仍读取标准环境变量（如 `OTEL_EXPORTER_OTLP_HEADERS`、
  `OTEL_EXPORTER_OTLP_TIMEOUT`）。这些变量由 OTel SDK 内部读取，
  **不在**本项目的 `envBindings` 契约与 envdocs 门禁内。

## 采样与传播

- 传播器只用 W3C `tracecontext`（`traceparent`），不启用 baggage（缩小跨服务数据面）。
- 采样器为 `ParentBased(TraceIDRatioBased)`：上游已有 sampled 决策时跟随，
  否则入口按比例采样。
- 采样只决定 **span 是否导出**；追踪中间件启用后，日志中的 `trace_id` 始终存在，
  即使这条链路未被采样。

## 安全与数据面

- Redis 明确关闭 `db.statement`（`redisotel.WithDBStatement(false)`）：本项目 Redis
  存放验证码、短信正文与 refresh token，原始命令会泄漏这些值。
- OAuth 出站请求通过 `telemetry.OAuthHTTPTransport` 包装（**不直接接入 `otelhttp`**）：
  Google `tokeninfo` 与微信 `sns/userinfo` 均在查询串中携带凭据（`id_token`/`access_token`），
  `otelhttp` 会记录 `url.full` 导致凭据进入 span；手写脱敏 `RoundTripper` 仅记录
  `oauth.provider`、`http.request.method`、`url.scheme`、`server.address`、`server.port`、
  `url.path` 与 `http.response.status_code`，并在 `RoundTripper` 与 `internal/oauth`
  共用 `internal/outbounderr` 统一错误分类与脱敏（剥离 `*url.Error` query/fragment/userinfo，
  并用固定安全分类替代底层错误原文）；span 错误事件、状态描述和 `error.type` 只记录分类，
  不记录错误对象里的 URL 或上游原文；
  同时不向第三方域名注入 `traceparent`。
- DB 保持 bunotel 默认，只记录占位符 SQL，不记录实参。
- 服务自身不向 span 追加 `user_id` 或业务 PII；用户通过日志的 `trace_id` 关联。
- otelgin 的内建属性包含 method、path（**不含 query**）、client IP、user agent、
  状态码与响应大小。访问 URL path 中的资源 ID 会进入 span——不要把敏感数据放进
  path 或 query。

## 失败语义

- **启动**：endpoint 非法或导出器构造失败 → 启动失败（fail fast）。
  生产环境最终导出走明文 `http`（`host:port` 且 `insecure=true`，或 URL scheme 为
  `http`）时启动打 Warn。
- **运行**：导出失败由全局 OTel error handler 转成 zap Warn，批处理丢弃该批，
  不阻塞请求；需要对导出失败配置日志告警。
- **关闭**：HTTP Server 停止后用 5s 预算刷出在途 span，失败只记 Warn，不改变退出码。

## 本地验证

1. 启动一个本地 collector（最小配置如下，镜像与配置路径以官方文档为准）：

   ```yaml
   receivers:
     otlp:
       protocols:
         http:
           endpoint: 0.0.0.0:4318
   exporters:
     debug: {}
   service:
     pipelines:
       traces:
         receivers: [otlp]
         exporters: [debug]
   ```

2. 以追踪开启方式启动服务：

   ```bash
   TRACING_ENABLED=true TRACING_ENDPOINT=localhost:4318 TRACING_INSECURE=true go run .
   ```

3. 发起一次请求（例如 `curl localhost:8080/health`），collector 的 debug 输出中应看到
   同名 `service.name` 的 HTTP span；若请求命中业务路由，还会出现 DB/Redis 子 span。

单元门禁：`go test ./internal/telemetry/`（内存导出器验证 span 命名、`traceparent`
提取与「Redis 不记录 db.statement」）。

## 与日志、指标的关系

| 能力 | 文档 | 关系 |
|---|---|---|
| 日志 | [logging.md](logging.md) | 访问日志与 service 日志在追踪启用时追加 `trace_id`/`span_id` |
| 指标 | [metrics.md](metrics.md) | Prometheus 指标保留；本服务不通过 OTel 导出 metrics/logs |

排障顺序：先按 `trace_id` 在追踪后端看耗时分解，再到日志中用同一 `trace_id`
或 `request_id` 检索上下文。

## 涉及文件

| 层级 | 路径 |
|---|---|
| provider / 适配器 | `internal/telemetry/telemetry.go` |
| 装配与生命周期 | `internal/app/app.go` |
| gin 中间件挂载 | `internal/http/router.go` |
| bun 埋点（PG/MySQL） | `internal/repo/factory/factory.go` |
| 访问日志字段 | `internal/http/middleware/access_log_fields.go` |
| service 错误日志字段 | `internal/service/logging.go` |
| OAuth 出站传输与脱敏 | `internal/oauth/http.go`、`internal/outbounderr/outbounderr.go`、`internal/app/app.go` |
