# 多数据库迁移待办（Step 2 后审计）

- 状态：审计快照，2026-12-08
- 审计基线：`main @ 4b87015`，CI run 47988692072 五个 job 全绿
- 范围：完成 bun 四步计划的 Step 3/4 与 Phase D 前置；不改 `repo.Storage`、service/handler 行为；不含 KV/Mongo
- 相关：[ADR 0001](adr/0001-bun-step2-slice.md)、[多数据库支持方案](db-strategy-proposal.md)、[选型短评](db-layer-selection-brief.md)、[raw SQL 台账](db-raw-sql-ledger.md)

## 结论（先看三条）

1. **删 sqlc 只被 PG Todos/Audit 阻塞**。sqlc 生成物只被 `repo/pg` 消费，MySQL 手写实现不依赖 sqlc；PG 两个模块迁到 bun 后即可删除 sqlc，不必等 MySQL bunstore。
2. **推荐顺序**：先扩 conformance（legacy 双引擎基线）→ PG Audit → PG Todos → PG 单池 → 删 sqlc → MySQL 方言 spike → MySQL bunstore → MySQL app/e2e。每一步都以前一步的 CI 绿为门槛。
3. **MySQL 正式支持承诺**以 conformance `bun` subtest + app/e2e 进 CI 为准；在那之前文档只能写「测试目标」，不能写「已支持」。

## 现状矩阵（已验证）

| 维度 | 现状 | 证据 |
|------|------|------|
| PG 生产实现 | bun 承载 users/OAuth/tx；legacy pgxpool 承载 Todos/Audit | [factory.go](../backend/internal/repo/factory/factory.go)、[bunstore/store.go](../backend/internal/repo/bunstore/store.go) |
| MySQL 生产实现 | 手写 `database/sql` 全量 Storage（users/OAuth/todos/audit/tx） | [mysql/store.go](../backend/internal/repo/mysql/store.go) |
| sqlc 消费者 | 仅 `repo/pg`（4 个 query 文件、生成物 `sqlc/gen`） | [sqlc.yaml](../backend/sqlc.yaml)、`grep -rn sqlcgen backend` |
| 共享 conformance | 仅 Users/OAuth；PG 跑 `legacy`+`bun`，MySQL 只跑 `legacy` | [conformance/env.go](../backend/internal/repo/conformance/env.go)、[pg/conformance_integration_test.go](../backend/internal/repo/pg/conformance_integration_test.go)、[mysql/conformance_integration_test.go](../backend/internal/repo/mysql/conformance_integration_test.go) |
| Todos/Audit 覆盖 | 各驱动包内集成测试 + dbparity 行为对比，无共享 conformance | [pg/integration_test.go](../backend/internal/repo/pg/integration_test.go)、[mysql/store_integration_test.go](../backend/internal/repo/mysql/store_integration_test.go)、[dbparity](../backend/internal/dbparity) |
| 连接池 | PG 过渡期双池，`DB_MAX_CONNS >= 2` 且 legacy 份额封顶；MySQL 单池 | [factory.go](../backend/internal/repo/factory/factory.go) |
| MySQL app/e2e | 未覆盖；app 集成与 e2e 只跑 PG+Redis | [app_integration_test.go](../backend/internal/app/app_integration_test.go)、[e2e/main_test.go](../backend/e2e/main_test.go) |
| 语句超时 | PG 已下发 `statement_timeout`；MySQL 未实现 | [postgres.go](../backend/internal/store/postgres.go)、[env-vars.md](env-vars.md) |
| MySQL bun 方言风险 | `RETURNING`、客户端 UUID、`ILIKE`、`CURRENT_TIMESTAMP(6)`、1062、死锁重试均未在 bun 路径验证 | [db-raw-sql-ledger.md](db-raw-sql-ledger.md) 方言相关节 |
| 文档/工具链 | README、architecture、tech guide、examples、Makefile、CI、lint 排除、rename 脚本仍带 sqlc/双池口径 | [README.md](../README.md)、[ci.yml](../.github/workflows/ci.yml)、[.golangci.yml](../backend/.golangci.yml) |

## Phase 0：决策与契约

- [ ] **T0-1（P0）写 ADR 0002**：锁定 Step 3（PG Audit/Todos + 单池 + 删 sqlc）与 Step 4（MySQL bunstore + MySQL app/e2e）的边界、门禁、时间盒、非目标。先 ADR 后代码。
  - 验收：ADR 状态 Accepted；明确 `repo.Storage` 与 service 不变；明确 MySQL e2e 是正式支持门槛。
- [ ] **T0-2（P0）确认 MySQL bunstore 是否在路线内**。默认：是（Phase C「单实现替换两套」）。
  - 若否：记录 ADR 例外，MySQL 保留手写实现；同时下调 MySQL 对外承诺，sqlc 仍可按 T2-6 删除。
- [ ] **T0-3（P1）确认 Todos 示例模块去留**。默认：保留并迁移；若删除，会改 `repo.Storage` 与 service，超出当前冻结契约，不默认选。

## Phase 1：先测后迁（legacy 双引擎基线）

- [ ] **T1-1（P0）扩展 conformance 到 Audit**：`Create` 追加、nil map 写 JSON null、operator/target 可空、`created_at` 由库填充；用 `Env.DB` 直接读回校验。按 ADR 0001 的迁移顺序（audit → todos）先行。
- [ ] **T1-2（P0）扩展 conformance 到 Todos**：Create/Get/List/Count/Update/Delete、跨用户隔离、not found 归一、分页顺序（`created_at DESC`，行间隔写入避免并列排序）。
- [ ] **T1-3（P0）接入 PG legacy 与 MySQL legacy subtest**，CI integration 绿。
  - 验收：同一套断言在两个 legacy 实现上通过；reset 已覆盖 `todos`/`admin_audit_logs`；任何失败先修基线，不得带病迁移。
- [ ] **T1-4（P1）更新 raw SQL 台账的 legacy 范围**：登记 Todos/Audit 的查询与方言分支，作为迁移对照。

## Phase 2：PG 单实现 + 删除 sqlc

- [ ] **T2-1（P0）bunstore 实现 Audit**：`Create` + JSON 序列化（nil → JSON null）；`Store.Audit()` 改为返回 bun 实现，不再委托 legacy；保持 0 整段 SQL 逃逸，片段登记台账。
- [ ] **T2-2（P0）bunstore 实现 Todos**：复用 users 的查询构造器风格；分页、排序、not found 与 legacy 一致；`Store.Todos()` 改为返回 bun 实现，不再委托 legacy。
- [ ] **T2-3（P0）PG conformance 增加 Audit/Todos 的 `bun` subtest**：与 legacy 同库双跑；Users/OAuth/tx 既有用例回归。
- [ ] **T2-4（P0）工厂 PG 切单池**：`bunstore.New`（legacy=nil），删除 pgxpool、`splitPGPool`、双池预算/日志、`DB.PGPool`；`DB_MAX_CONNS >= 2` 约束删除。
  - 验收：`DB_MAX_CONNS=1` 可启动；`PGPool` 字段与 pgxpool collector 不再注册；`statement_timeout` 在 SQLDB 上仍生效；Close 只关 SQLDB。
- [ ] **T2-5（P0）测试与文档同步**：factory 集成测试改单池断言；`metrics.md`/`env-vars.md`/`deploy.md`/`.env.example` 去掉双池口径；记录 `impl` label 的去留决策。
- [ ] **T2-6（P1）删除 sqlc 与 pg legacy**：`sqlc/query`、`sqlc/gen`、`sqlc.yaml`、`pg` 包、Makefile `sqlc`、CI 安装/校验步骤、lint 排除、`backend/docs/sqlc.md`、rename 脚本跳过路径；`go mod tidy`；双 tag lint + CI 全绿。
  - 验收：`grep -rn sqlcgen backend` 为空；删除 PG `legacy` conformance subtest 前确认 Users/OAuth/tx 的 `bun` 用例仍绿；sqlc drift 检查移除后其余闸门原样通过；覆盖率按 CI 实测重估，不得静默降门槛。
- [ ] **T2-7（P1）raw SQL 台账收尾**：范围收敛到 bunstore + test-only upsert；删除 legacy 行；复核命令更新。

## Phase 3：MySQL 单实现 + 正式支持门槛

- [ ] **T3-1（P0）方言 spike（时间盒 1 天，硬门禁）**：按台账方言表验证 bun `mysqldialect`：客户端 UUID、无 `RETURNING` 的插入/回查、UUID 扫描、`CURRENT_TIMESTAMP(6)`、JSON、`ILIKE`→`LIKE`、1062 归一、LastAdmin 死锁/隔离、借用连接的 Close 语义。
  - 验收：每项 pass/fail 有测试或命令证据；任一硬门禁失败即停止，记录后回到 ADR 决策。
- [ ] **T3-2（P1）实现 MySQL 方言分支**：插入/回查、`email = ?`、过滤器 `LIKE`、`CURRENT_TIMESTAMP(6)`、`wrapErr` 加 1062、必要的死锁重试；保持 0 整段 SQL 逃逸。
- [ ] **T3-3（P1）MySQL conformance 增加 `bun` subtest**：测试夹具用 `NewBorrowed` 包住共享的 `*sql.DB`，验证借用方 Close 不关闭持有方句柄。
- [ ] **T3-4（P1）工厂 MySQL 切 bunstore**：删除手写 mysql 生产实现后，由 bun `New` 拥有 `store.NewMySQL` 返回的句柄（`NewBorrowed` 只用于测试或两者短暂并存期）；mysql 包的迁移/parity 测试保留到确认不再需要。
- [ ] **T3-5（P0，正式支持门槛）MySQL app/e2e**：app 启动/ready/shutdown + 现有 HTTP e2e（auth/todos/admin/OAuth）在 MySQL+Redis 上跑通；新增 CI job 或参数化 driver。
- [ ] **T3-6（P1）MySQL 语句超时（P1-5 遗留）**：评估 `max_execution_time`（仅 SELECT）或明确「不支持」；若实现，加集成断言（如 `SELECT SLEEP` 返回 3024）；文档写清限制。
- [ ] **T3-7（P2）清理 mysql 手写实现与驱动特化测试**：删除生产实现与对应集成测试；dbparity、迁移升级回放测试保留。

## Phase 4：迁移标准化（Phase D，独立立项）

- [ ] **T4-1（P2）Atlas 声明式 schema + drift check**：PG/MySQL 双版生成；golang-migrate 继续执行；custom migration 明确标注不参与生成。
- [ ] **T4-2（P2）文档与承诺收口**：README「选择数据库」章节、能力矩阵（实测支持/协议兼容/明确不支持）、《新增一种方言》runbook；MySQL 支持表述与 CI 矩阵一致。
- [ ] **T4-3（P2）治理遗留（非阻塞，不与迁移混做）**：P2-12 `LIKE '%kw%'` + OFFSET、N-8 审计写入非事务、P2-13 `oauth.wechat.app_secret` 零消费。

## 门禁与 CI 映射

| 门禁 | 触发阶段 | 判定 |
|------|----------|------|
| G1 | Phase 1 | PG/MySQL legacy conformance（Users/OAuth/Audit/Todos）全绿 |
| G2 | Phase 2 | PG conformance `legacy`+`bun` 全绿；PG app/e2e 全绿；单池启动/Close/timeout 断言通过 |
| G3 | Phase 2 | sqlc 零消费者后删除；sqlc drift 步骤移除，其余 CI job 全绿 |
| G4 | Phase 3 | MySQL conformance `legacy`+`bun` 全绿；MySQL app/e2e 全绿；语句超时有结论 |
| G5 | 全程 | dbparity 结构/行为、迁移升级回放、五 job CI 保持绿；integration/lint 双 tag 模式不退化 |

本地复核命令（与 CI 同口径）：

```bash
cd backend
gofmt -l .
go build ./...
go test ./...
golangci-lint run ./...
golangci-lint run --build-tags=integration ./...
go vet -tags=integration ./...
```

## 开放决策

1. **D1 MySQL bunstore 是否强制**：默认强制；否则需要 ADR 例外并下调支持承诺。
2. **D2 MySQL app/e2e 是否为正式支持门槛**：默认是；ADR 0001 已把它列为「另立 gate」，本清单将其落为 T3-5。
3. **D3 `impl` label 去留**：单池后 `impl` 只剩一个值；保留便于看板连续性，移除减少噪声，二选一在 T2-5 记录。
4. **D4 MySQL 语句超时能力边界**：`max_execution_time` 只覆盖 SELECT；是否接受「DML 靠请求级 timeout」需在 T3-6 写清。
5. **D5 删除 mysql 手写实现的时点**：必须在 T3-3/T3-5 绿后；迁移/parity 测试是引擎 oracle，不随实现删除。

## 估算与停止规则

- 量级：Phase 0 约 0.5 天；Phase 1 约 1 天；Phase 2 约 3 天；Phase 3 约 4–6 天；Phase 4 约 3–5 天。合计约 2–3 周，不是承诺。
- 停止规则：任一硬门禁红即停止扩展，记录失败项与数字；不把未覆盖项当成 0；不为了变绿跳过数据或用固定 sleep 掩盖竞态。

## 不在本审计范围

- `repo.Storage` 契约与 service/handler 行为改动；KV/Redis 与 MongoDB；迁移工具从 golang-migrate 切走；P2 治理项（仅列 T4-3，不与迁移混做）。
