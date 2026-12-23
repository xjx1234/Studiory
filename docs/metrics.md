# 指标与可观测（Prometheus）

应用在 `/metrics` 暴露 Prometheus 文本格式指标。应用只输出**原始指标**（计数器 / 直方图 / Gauge），
QPS、P99、错误率等由 Prometheus / Grafana 用 PromQL 派生。

分布式追踪与本指标并行存在（traces-only）：本服务**不通过 OTel 导出 metrics/logs**，
详见 [tracing.md](tracing.md)。

## 开关与安全

由 `metrics.enabled` 控制（环境变量 `METRICS_ENABLED`），默认 `true`。

```yaml
metrics:
  enabled: true
  token: ""                   # /metrics bearer token，生产环境必须配置
```

- 关闭后不注册中间件，也不挂载 `/metrics` 端点。
- **应用层保护**：`metrics.token` 非空时，`/metrics` 端点要求 `Authorization: Bearer <token>` 才能访问（常数时间比较）。对应 Prometheus `scrape_config` 的 `bearer_token` 字段；**不支持** `?token=` query 参数（会随访问日志落盘）。
- **生产环境强制**：`config.Validate()` 在生产模式下要求 `metrics.enabled=true` 时必须配置 `metrics.token`，防止绕过 Ingress 直连暴露指标。
- 开发环境 `token` 为空时 `/metrics` 无鉴权，方便本地调试。
- 网络层（Ingress `server-snippet` 返回 403）与应用层 bearer token 构成双重防护。

## 暴露的指标

### HTTP

| 指标 | 类型 | label | 说明 |
|------|------|-------|------|
| `http_requests_total` | counter | `method`, `route`, `status` | 请求总数 |
| `http_request_duration_seconds` | histogram | `method`, `route`, `status` | 请求耗时分布 |
| `http_requests_in_flight` | gauge | — | 当前在途请求数 |

> `route` 用**路由模板**（如 `/api/v1/user/todos/:id`）而非真实路径，未匹配路由统一记为 `unmatched`，避免 label 基数爆炸。

### 验证码下发

| 指标 | 类型 | label | 说明 |
|------|------|-------|------|
| `auth_code_send_total` | counter | `channel`, `outcome` | 验证码下发次数 |
| `auth_code_cleanup_total` | counter | `channel`, `result` | 下发失败后清理冷却/验证码键的次数 |

- `channel`：`sms` / `email` / `unknown`（请求体里的其它值统一归为 `unknown`，避免标签基数无上限）。
- `outcome`：`sent` / `cooldown` / `target_quota` / `ip_quota` / `unsupported_channel` /
  `invalid_request` / `storage_error` / `dispatch_error`。
- `result`：`ok` / `error`。清理走独立于请求的 ctx（`context.WithoutCancel` + 独立超时），
  慢 SMTP 把请求预算耗尽后仍能真的删掉键。`error` 持续非 0 意味着用户看不到邮件、重试又被 429，
  同时日配额已在下发前扣掉（配额按请求计数，不因下发失败退还）。
- 只在 `metrics.enabled=true` 时装配；关闭指标时会传 nil observer，业务逻辑不受影响。

### 限流

| 指标 | 类型 | label | 说明 |
|------|------|-------|------|
| `rate_limit_store_fallback_total` | counter | `scope` | 限流存储从 Redis 降级为进程内内存的次数 |

- `scope`：`ip`（公开路由按客户端 IP）/ `uid`（已鉴权路由按 user_id）。
- 降级在 **store 初始化（进程启动）时判定一次**，不是每次请求累加：单进程内每个 `scope` 最多 +1，
  所以这条指标读的是「有没有发生过」，不要用 rate() 看趋势。
- 非 0 表示限流计数只在单个副本内生效：**多副本部署下实际阈值≈配置值 × 副本数**，
  429 会比预期少得多。降级同时打 `logger.Error`，因此关掉指标（`metrics.enabled=false`）也看得见。

### 审计写入（admin 管理操作）

| 指标 | 类型 | label | 说明 |
|------|------|-------|------|
| `admin_audit_write_failed_total` | counter | `reason` | 审计写入失败次数（变更已回滚或操作被拒绝） |

- `reason`：`invalid_actor`（操作者 ID 解析失败，操作在开启事务前被拒绝）/
  `create_failed`（审计入库失败，业务变更已整体回滚）。
- 变更与审计同事务（fail-closed，[ADR 0003](adr/0003-n8-audit-same-tx.md)）：审计写不进去，
  角色/状态变更就不会生效，接口返回 500。非 0 表示**有管理操作被拒绝**，不存在
  「变更已生效但无审计」的窗口；排查方向是审计库可用性与调用链里的非法操作者 ID。
- MySQL 方言对 1213 死锁会整事务重试，指标在事务执行器外判定：重试后成功不计失败。
- 只在 `metrics.enabled=true` 时装配；关闭指标时传 nil observer，业务逻辑不受影响。

告警示例（`for: 10m` 让告警只覆盖**持续**失败）：

```yaml
- alert: AdminAuditWriteFailed
  expr: sum by (reason) (increase(admin_audit_write_failed_total[5m])) > 0
  for: 10m
  annotations:
    summary: "后台审计写入持续失败（{{ $labels.reason }}）"
    description: "管理操作被拒绝/回滚（fail-closed）：排查审计库可用性与服务端日志（见 docs/metrics.md「审计写入」处置）"
```

**处置**：`create_failed` 表示审计库写入失败，对应管理操作已回滚、调用方收到 500；
按 `LogInternal` 日志（`UpdateRole/SetStatus: audit write failed, change rolled back`，带
request_id、操作者与目标）定位审计库故障，恢复后由调用方重试即可（不会出现半写状态）。
`invalid_actor` 表示上游传入了无法解析的操作者 ID（`invalid actor id` 日志），需回溯调用链，
正常经 JWT 中间件的请求不会出现。

### 刷新令牌重放（auth）

| 指标 | 类型 | label | 说明 |
|------|------|-------|------|
| `auth_refresh_replay_total` | counter | `result` | refresh token 重放检测次数（按处置结果） |

- `result`：`revoked`（已吊销整族会话，refresh/access 立即失效）/ `revoke_failed`（吊销失败，
  会话可能在 TTL 内继续有效，需人工排查）/ `no_session`（token 无 `sid` 或未启用会话存储，
  仅拒绝本次刷新）。
- 重放判定基于原子 `SET NX` 黑名单（见 [session.md](session.md)），**并发重复刷新落败的一方
  也会计入**，客户端应串行化刷新。
- 只在 `metrics.enabled=true` 时装配；关闭指标时 observer 为 nil，业务逻辑不受影响。

告警示例（重放增长通常意味着凭证泄露或客户端并发刷新 bug）：

```yaml
- alert: AuthRefreshReplay
  expr: sum by (result) (increase(auth_refresh_replay_total[10m])) > 0
  for: 5m
  annotations:
    summary: "检测到 refresh token 重放（{{ $labels.result }}）"
    description: "凭证可能泄露或客户端并发刷新；revoked 表示会话已被吊销，revoke_failed 需立即排查 Redis 与会话状态"
```

### 会话吊销补偿（revocation）

| 指标 | 类型 | label | 说明 |
|------|------|-------|------|
| `session_revocation_pending` | gauge | — | 最近成功采样的共享 outbox 总行数，含退避中的任务，不再受批次上限影响 |
| `session_revocation_due` | gauge | — | 同一聚合查询中 `next_attempt_at <= 本轮起点` 的任务数 |
| `session_revocation_batch_size` | gauge | — | 本实例最近成功提取的行数，默认最多 100，不代表已成功处理的行数 |
| `session_revocation_snapshot_timestamp_seconds` | gauge | — | 最近一次成功统计总数与到期数的轮次起点（Unix 秒），0 表示尚无成功快照 |
| `session_revocation_reconcile_total` | counter | `result` | 单条补偿处置次数：`revoked` 成功、`failed` 吊销失败、`clear_failed` 清理失败 |

**升级注意**：原来用 `session_revocation_pending` 看本轮取数的查询应改用 `session_revocation_batch_size`。若 150 条到期、20 条退避，三个读数分别为总数 170、到期 150、批次 100。全部退避时，后两者可以为 0，不能据此断言积压已清空。

- 仅打开指标时，每个实例在每轮成功提取后、执行本批吊销前发起一次聚合查询（默认每 30 秒，统计超时上限 1 秒，受整轮剩余预算约束）。业务请求和 `/metrics` 抓取不触发统计。聚合失败不阻断补偿，总量、到期数和时间戳保留上次成功值；列表失败则批次也不更新。先核对快照时间再判断积压，实时排障可[直接查表](session.md)。
- 多实例读取同一 outbox，**不要把各副本的总数或到期数相加**。优先选相同数据库中时间戳最新的有效副本；同一副本的 `pending - due` 是暂未到期量。列表与全表统计为两次独立读取，其他副本可能同时清理。批次与处置计数按实例解释，并非去重用户数。

### SQL 连接池（database/sql，两种驱动均为 bun 单池）

| 指标 | 类型 | 说明 |
|------|------|------|
| `database_sql_open_connections` | gauge | 当前打开连接数 |
| `database_sql_max_open_connections` | gauge | 最大打开连接数（`DB_MAX_CONNS`） |
| `database_sql_in_use_connections` | gauge | 已占用连接数 |
| `database_sql_idle_connections` | gauge | 空闲连接数 |
| `database_sql_wait_count_total` | counter | 等待连接累计次数 |
| `database_sql_wait_duration_seconds_total` | counter | 等待连接累计耗时 |

`database_sql_*` 带常量 label `impl`，取值恒为 `bun`（T3-4 起 MySQL 生产实现与 PG 同为 bunstore）。
既有按 `impl="legacy"` 过滤 MySQL 的看板/告警会静默查不到数据，需改为 `impl="bun"`（或直接按 job/instance 区分）；
跨引擎聚合不再能靠 `impl` 区分。
两种驱动都是单池，`database_sql_max_open_connections` 即 `DB_MAX_CONNS`。

### Redis 连接池（go-redis）

| 指标 | 类型 | 说明 |
|------|------|------|
| `redis_pool_total_conns` | gauge | 当前连接总数 |
| `redis_pool_idle_conns` | gauge | 空闲连接数 |
| `redis_pool_hits_total` | counter | 命中空闲连接次数 |
| `redis_pool_misses_total` | counter | 未命中（需新建）次数 |
| `redis_pool_timeouts_total` | counter | 等待连接超时次数 |
| `redis_pool_stale_conns` | counter | 移除的陈旧连接数 |

此外还包含 `client_golang` 默认的 Go runtime（goroutine / GC / 内存）与进程（CPU / FD）指标。

## 常用 PromQL

```promql
# QPS（每秒请求数，按路由）
sum by (route) (rate(http_requests_total[1m]))

# 错误率（5xx 占比）
sum(rate(http_requests_total{status=~"5.."}[5m]))
  / sum(rate(http_requests_total[5m]))

# P99 延迟（按路由）
histogram_quantile(0.99,
  sum by (le, route) (rate(http_request_duration_seconds_bucket[5m])))

# 平均延迟
sum(rate(http_request_duration_seconds_sum[5m]))
  / sum(rate(http_request_duration_seconds_count[5m]))

# 验证码下发结果分布（定位配额/冷却/下发失败）
sum by (channel, outcome) (rate(auth_code_send_total[5m]))

# PG/MySQL 连接池占用率
database_sql_in_use_connections / database_sql_max_open_connections

# Redis 连接池未命中率
rate(redis_pool_misses_total[5m])
  / (rate(redis_pool_hits_total[5m]) + rate(redis_pool_misses_total[5m]))

# 下发失败占比（慢 SMTP / 网关故障的主信号，适合做告警；阈值按自身量级定）
sum(rate(auth_code_send_total{outcome="dispatch_error"}[10m]))
  / sum(rate(auth_code_send_total[10m]))

# 清理失败：持续非 0 表示用户除了收不到验证码，还要再被冷却键挡 60 秒，且日配额已白扣
sum by (channel) (rate(auth_code_cleanup_total{result="error"}[10m]))

# 限流降级（启动期判定，用 increase 而非 rate）
sum by (scope) (increase(rate_limit_store_fallback_total[1h])) > 0

# 审计写入失败：非 0 表示管理操作被拒绝/回滚（fail-closed），排查审计库与非法操作者 ID
sum by (reason) (increase(admin_audit_write_failed_total[10m])) > 0

# refresh token 重放：revoked 通常意味着凭证泄露/并发刷新；revoke_failed 需立即处置
sum by (result) (increase(auth_refresh_replay_total[10m])) > 0
```

> 配额按**请求**计数，下发失败不退还（滚动 24h 窗口，见 [code-sender.md](code-sender.md)）。
> 因此 `dispatch_error` 与 `auth_code_cleanup_total{result="error"}` 同时上升时，
> 单个目标可能在窗口内被自己的重试打进 `target_quota`，只看 5xx 率会低估影响面。

## 本地验证

```bash
make run
# 开发环境（token 为空）可直接访问
curl -s http://localhost:8080/metrics | head -40

# 生产环境（token 非空）需携带 bearer token
curl -s -H "Authorization: Bearer <METRICS_TOKEN>" http://localhost:8080/metrics | head -40
```
