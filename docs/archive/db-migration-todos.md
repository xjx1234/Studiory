# 多数据库迁移记录（Step 2 后审计，已完成）

> **状态：已完成并归档（2026-12-23）**。T2-0…T4-3、N8-1 全部落地，G1–G5 门禁均通过，MySQL 已按 G4
> 进入正式支持；本文件保留为迁移过程的验收记录与 CI 证据索引，**不是待办清单**。现行口径见
> [README 数据库章节](../../README.md#选择数据库db_driver)、[架构说明](../architecture.md)与
> [raw SQL 台账](../db-raw-sql-ledger.md)；新增方言按[新增方言 runbook](../add-dialect.md)另立记录。
>
> 初始审计快照 2026-12-08，最后修订 2026-12-10（修订 5）。

- 现状矩阵基线：`main @ c5ef5dc`（T2-0..T2-6 完成），CI run 48240666238 五个 job 全绿
- 范围：完成 bun 四步计划的 Step 3/4 与 Phase D 前置；不改 `repo.Storage`、service/handler 行为；不含 KV/Mongo
- 相关：[ADR 0001](../adr/0001-bun-step2-slice.md)、[ADR 0002](../adr/0002-bun-step3-4-boundaries.md)、[多数据库支持方案](db-strategy-proposal.md)、[选型短评](db-layer-selection-brief.md)、[raw SQL 台账](../db-raw-sql-ledger.md)

## 结论（先看四条）

1. **删 sqlc 只被 PG Todos/Audit 阻塞**。sqlc 生成物只被 `repo/pg` 消费，MySQL 手写实现不依赖 sqlc；PG 两个模块迁到 bun、切单池后即可删除 sqlc，不必等 MySQL bunstore。（已完成：T2-6 删除 sqlc 与 `repo/pg`。）
2. **推荐顺序**：先扩 conformance（legacy 双引擎基线）→ PG Audit → PG Todos → PG 单池 → 删 sqlc → MySQL 方言 spike → MySQL bunstore → MySQL app/e2e。每一步都以前一步的 CI 绿为门槛。
3. **Audit 的 repo SQL 目前零执行测试**（审计时状态；已由 T1-1 的共享 Audit conformance 解决）。service 层有 `FakeAuditRepo` 单测，e2e 的 admin 流程只做 ping/list/get，`pg/audit_repo.go`、`mysql/audit_repo.go` 的 INSERT/JSON 编码没有真实执行路径；T1-1 是从 0 建立第一条 SQL 断言，不是「抽离现有用例」。
4. **MySQL 正式支持承诺**以 conformance `bun` subtest + app/e2e 进 CI 为准；在那之前文档只能写「测试目标」。README 当前没有 MySQL 支持表述，新增章节时按测试目标写。

## 现状矩阵（已验证）

| 维度 | 现状 | 证据 |
|------|------|------|
| PG 生产实现 | bun 单池承载全量 Storage（users/OAuth/todos/audit/tx）；`repo/pg` 与 sqlc 已删除 | [factory.go](../../backend/internal/repo/factory/factory.go)、[bunstore/store.go](../../backend/internal/repo/bunstore/store.go) |
| MySQL 生产实现 | bun 单池（T3-4 起，与 PG 同实现）；手写 `database/sql` 实现已删除（T3-7）；G4 已达成（T3-5 app/e2e + T3-6 语句超时结论），「正式支持」表述收口归 T4-2 | [factory.go](../../backend/internal/repo/factory/factory.go)、[dialect_mysql.go](../../backend/internal/repo/bunstore/dialect_mysql.go) |
| sqlc 消费者 | 无；sqlc（query/gen/yaml、Makefile 目标、CI 安装/校验步骤、lint 排除）随 T2-6 删除 | `grep -rn "repo/sqlc" backend`（应为空） |
| 共享 conformance | Users/OAuth/tx/Todos/Audit 全量套件；PG 与 MySQL 都只跑 `bun`（MySQL 的 `legacy` 子测试随 T3-7 删除） | [conformance/env.go](../../backend/internal/repo/conformance/env.go)、[mysqlharness 套件入口](../../backend/internal/repo/conformance/mysqlharness/conformance_test.go) |
| conformance harness 位置 | `TestMain`、容器、`testDB`、锁等待夹具在 `conformance/pgharness` 与 `conformance/mysqlharness`（ADR 0002 决策 4）；迁移回放/upsert/引擎细节断言已迁入 mysqlharness（T3-7） | [pgharness/main_test.go](../../backend/internal/repo/conformance/pgharness/main_test.go)、[mysqlharness/main_test.go](../../backend/internal/repo/conformance/mysqlharness/main_test.go) |
| Todos 覆盖 | PG 与 MySQL 都跑共享 conformance（均仅 `bun`） | [conformance/todos.go](https://github.com/xjx1234/Studiory/blob/a2483fddbbfdfccf108fd36ca07c43c27851c0a1/backend/internal/repo/conformance/todos.go)、[mysqlharness 套件入口](../../backend/internal/repo/conformance/mysqlharness/conformance_test.go) |
| Audit 覆盖 | PG 与 MySQL 都跑共享 Audit conformance（均仅 `bun`）；service 层保留 `FakeAuditRepo` 单测；e2e 已覆盖一次真实审计写入（T1-0） | [conformance/audit.go](../../backend/internal/repo/conformance/audit.go)、[mysqlharness 套件入口](../../backend/internal/repo/conformance/mysqlharness/conformance_test.go)、[e2e/api_test.go](../../backend/e2e/api_test.go) |
| dbparity 边界 | 只覆盖结构对齐、外键级联/置空、迁移回放；**不是 Todos/Audit 的 CRUD oracle** | [behavior_integration_test.go](../../backend/internal/dbparity/behavior_integration_test.go) |
| e2e 装配 | 通过 `app.App` 的 `repo.Storage` 装配管理员，不再 import `repo/pg` | [e2e/main_test.go](../../backend/e2e/main_test.go) |
| 连接池 | PG 单池（bun 拥有并关闭 SQLDB）；MySQL 单池 | [factory.go](../../backend/internal/repo/factory/factory.go) |
| MySQL app/e2e | app 启动链与 HTTP e2e 双驱动：`E2E_DB_DRIVER` 默认 postgres，MySQL 走独立 CI job `E2E (MySQL)`（T3-5） | [app_integration_test.go](../../backend/internal/app/app_integration_test.go)、[e2e/main_test.go](../../backend/e2e/main_test.go)、[ci.yml](../../.github/workflows/ci.yml) |
| 语句超时 | PG 下发 `statement_timeout`；MySQL 经 DSN 参数下发 `max_execution_time` + `innodb_lock_wait_timeout`（T3-6） | [postgres.go](../../backend/internal/store/postgres.go)、[mysql.go](../../backend/internal/store/mysql.go)、[env-vars.md](../env-vars.md) |
| MySQL bun 方言 | 已验证：无 `RETURNING`/`ILIKE`；客户端 UUID、`CURRENT_TIMESTAMP(6)`、1062→`ErrAlreadyExists`、1213 重试、JSON 绑定均在 bun 路径经 T3-1 spike 与 T3-3 conformance 双跑实测（含转义与 collation 口径） | [db-raw-sql-ledger.md](../db-raw-sql-ledger.md) 方言相关节、[mysqlharness 套件入口](../../backend/internal/repo/conformance/mysqlharness/conformance_test.go) |
| 文档/工具链 | README、architecture、tech guide、examples、Makefile、CI、lint、rename 脚本已去 sqlc/双池口径；raw SQL 台账已收敛为 bunstore + test-only upsert；历史研究文档保留 | [README.md](../../README.md)、[ci.yml](../../.github/workflows/ci.yml)、[.golangci.yml](../../backend/.golangci.yml) |

## Phase 0：决策与契约

- [x] **T0-1（P0）写 ADR 0002**：[ADR 0002](../adr/0002-bun-step3-4-boundaries.md) 已 Accepted（2026-12-08），锁定 Step 3/4 的边界、门禁、时间盒与非目标。
  - 已决定：bunstore 单包 + dialect 策略、harness 落 `conformance/pgharness`/`mysqlharness`、MySQL「正式支持」以 G4 为准。
- [x] **T0-2（P0）确认 MySQL bunstore 是否在路线内**：ADR 0002 决策 2/8 已收口为「在路线内，带止损」。
  - 止损判据：方言差异只允许落在 `dialect_mysql.go` 与台账；共享文件出现 driver 分支，或 upsert/LastAdmin 无法收敛到可审计的少数片段，就保留手写 MySQL、删除 MySQL bun 代码与 `NewBorrowed`。
- [x] **T0-3（P1）确认 Todos 示例模块去留**。默认：保留并迁移；若删除，会改 `repo.Storage` 与 service，超出当前冻结契约，不默认选。（2026-12-09 已确认保留并迁移。）

## Phase 1：先测后迁（legacy 双引擎基线）

- [x] **T1-0（P0，Audit 迁移前置）e2e 触发审计写入**：在 `TestAdminUsersFlow` 增加一次 `PATCH /api/v1/admin/users/:id/role` 或 `/status`（选不会命中 LastAdmin 的目标），让 PG 的审计链路至少经 HTTP 路径执行；如需断言，在 `TestMain` 保留 `app.App` 引用、用 `a.SQLDB` 查询 `admin_audit_logs`（不从 testutil 旁路取句柄），PG/MySQL 分别做 `::text` / `CAST(... AS CHAR)`，且只比较单键 map 的文本。
- [x] **T1-1（P0）从零建立 Audit conformance**：`Create` 追加、nil map 写 JSON null、operator/target 可空、`created_at` 由库填充；用 `Env.DB` 读回校验，JSON 读回用 PG `::text` / MySQL `CAST(... AS CHAR)`。共享断言只比较单键 map 的文本，或多键时按 key 取值断言——整段比较多键 JSON 文本不可靠（键序与空白不保证跨引擎一致）；同时区分 SQL NULL（扫到 `*string` 为 nil）与 JSON null（文本 `"null"`），nil map 必须断言为后者。按 ADR 0001 的迁移顺序（audit → todos）先行。
- [x] **T1-2（P0）建立 Todos conformance**：Create/Get/List/Count/Update/Delete、跨用户隔离、not found 归一、分页顺序（`created_at DESC`，行间隔写入避免并列排序）。现有断言在各驱动包内，需要改写成只依赖 `repo.Storage` + `Env.DB` 的共享用例。
- [x] **T1-3（P0）修 conformance 夹具并接入 legacy 双引擎**：
  - 单一决定：`BlockUsers`/`WaitForLockWaiters` 改为按套件可选，或拆分 `RunUsers/RunTodos/RunAudit`，避免 Todos/Audit 依赖无意义的锁夹具。
  - 原「`Env.Placeholder(n)`」动作已不需要：共享套件内已无占位符（审计读取为无参查询，`reset`/`countActiveAdmins` 用字面量）；方言 harness 内部的 `$1`/`?` 属于实现细节，不引入套件。
  - 验收：PG legacy 与 MySQL legacy 的 Users/OAuth/Audit/Todos 全绿；dbparity 只作结构/外键补充，不替代 CRUD 断言。
- [x] **T1-4（P1）更新 raw SQL 台账的 legacy 范围**：登记 Todos/Audit 的查询与方言分支，作为迁移对照。

## Phase 2：PG 单实现 + 删除 sqlc

- [x] **T2-0（P0）引入 dialect 接缝并统一 users/OAuth 写入**：按 ADR 0002 决策 2/3，把错误映射、事务重试与隔离、时间戳表达式、插入/更新策略、关键字/大小写算子收进 `dialect.go` + `dialect_pg.go`；users/OAuth 的 Create 改为客户端 UUID + 显式列 + Exec 回查，update 走 Exec 后回查，去掉 `Returning("*")` 依赖。
  - 借现有 Users/OAuth conformance 的 `legacy`+`bun` 双跑验证，不依赖 T1-1/T1-2 的 Audit/Todos 套件；先于 T2-1/T2-2 合并。
  - 验收：conformance 双跑绿；`wrapErr` 的 23505 判断与 `withAdminTx` 的隔离/重试不再以引擎条件写在共享文件。
- [x] **T2-1（P0）bunstore 实现 Audit**：`Create` + JSON 序列化（nil → JSON null）；`Store.Audit()` 改为返回 bun 实现，不再委托 legacy；INSERT 显式列 `id, operator_id, target_id, action, before_value, after_value`。
  - `id` 由 Go 侧生成并显式写入（MySQL 无库默认，PG 也可接受显式 id）；`created_at` 不进 INSERT，交给库默认。不得写入零值 UUID。
  - `before_value`/`after_value` 落 `type:jsonb` + `json.RawMessage`：已对照 pinned bun 源码（`schema/append_value.go` 的 `FieldAppender`/`AppendJSONValue`）并经 conformance 实测确认，该 tag **参与 DML 编码**（字段值先 `json.Marshal` 再内联进 INSERT）；`string` 会被再编码成 JSON 字符串、`[]byte` 会变成 base64 字符串，`json.RawMessage` 才原样透传。MySQL 侧的 `AppendJSON` 支持仍由 T3-1 验证。进台账；共享读回用 `::text` / `CAST(... AS CHAR)`，但按 T1-1 的规则只做单键/逐 key 断言，并区分 JSON null 文本与 SQL NULL。
- [x] **T2-2（P0）bunstore 实现 Todos**：复用 users 的查询构造器风格；分页、排序、not found 与 legacy 一致；`Store.Todos()` 改为返回 bun 实现。
  - INSERT 显式列 `id, user_id, title`；`id` 由 Go 侧生成（MySQL 无库默认），`created_at`/`updated_at` 不写；不得写入零值 UUID 或零值时间。
  - 已知后果：Create 写入成功但回查失败后，调用方重试会以新客户端 UUID 重插 → 产生重复行（todos 除主键外无业务唯一键，legacy MySQL 同语义），不是 `ErrAlreadyExists`；登记于[台账](../db-raw-sql-ledger.md)「生产片段：bunstore Todos」。
- [x] **T2-3（P0）迁移 conformance harness 并加 PG `bun` subtest**：在删除 `pg` 包前，把容器/迁移/`testDB`/`pollLockWaiters` 迁到 `internal/repo/conformance/pgharness`（ADR 0002 决策 4），复用 `testutil/integration.StartPostgres` 并确保 Close；CI 步骤路径同步指向 harness 包。与 T2-4 同一 PR，先加 bun subtest 再切单池。
  - 新 harness 只调用 `RunUsers`/`RunTodos`/`RunAudit` 三个入口，不新增容器参数。
  - harness 不依赖实现包：`pollLockWaiters` 走 `testDB`（`pg_locks` 是实例级视图），删除 `repo/pg` 时只移除 `legacy` subtest。`make test-integration` 与 CI 路径均已指向 harness 包（此前 Makefile 仍指 `repo/pg`，本地会静默跳过 PG conformance）。
- [x] **T2-4（P0）工厂与 app 切 PG 单池**：
  - 工厂：`bunstore.New` 成为唯一实现；删除 pgxpool、`splitPGPool`、双池预算/日志、`DB.PGPool`；`DB_MAX_CONNS >= 2` 约束删除。
  - 保留 bun 分支现有的 `MinConns <= MaxConns` clamp（[factory.go](../../backend/internal/repo/factory/factory.go) 双池代码里的钳制逻辑），否则 `DB_MIN_CONNS=2 / DB_MAX_CONNS=1` 时日志与 `SetMaxIdleConns` 实际口径会漂。
  - bunstore：T2-1/T2-2 完成后删除 `legacy` 字段与 Todos/Audit 委托，`Ping`/`Close` 中的 legacy 分支一并删除（legacy 已无业务用途）；`New` 只拥有并关闭 bun 句柄，`NewBorrowed` 仅测试双跑使用、不进入生产工厂，按 ADR 0002 决策 5 消除 `New(db, nil)` 的隐式非 nil 前提。
  - app：删除 `App.PGPool` 字段、`Close()` 的 PGPool 分支、pgxpool collector 注册；`app_integration_test` 改单池断言。
  - e2e：`e2eStore` 从 `*pg.Store` 改为 `repo.Storage`（`a.Store`），解除对 `repo/pg` 的编译依赖，并让管理员创建走 bun 写路径。
  - 验收：`DB_MAX_CONNS=1` 可启动；`statement_timeout` 在 SQLDB 上仍生效；Close 只关 SQLDB；e2e 不再 import `repo/pg`。
- [x] **T2-5（P0）测试与文档同步**：删除已无调用方的 `store.NewPostgres` 与无注册方的 `metrics/pgx_collector.go`；记录 `impl` label 去留决策（单池后取值不变：PG=`bun`、MySQL=`legacy`，记于 ADR 0002 修订条目与 `metrics.md`）。factory 集成测试单池断言与 `metrics.md`/`env-vars.md`/`deploy.md`/`.env.example` 的双池口径已在 T2-4 随行为变化同步；`pgxpool` 依赖保留到 T2-6 删包后统一 `go mod tidy`。
- [x] **T2-6（P1）删除 sqlc 与 pg legacy**：`sqlc/query`、`sqlc/gen`、`sqlc.yaml`、`pg` 包、Makefile `sqlc`、CI 安装/校验步骤、lint 排除、`backend/docs/sqlc.md`、rename 脚本跳过路径。
  - 同步扫描文档与约束测试：`docs/architecture.md` 的 sqlc 整节、`constraints_test.go` 中以 `repo/pg`/`sqlc/gen` 为路径的悬空示例、README/tech guide/examples 的 sqlc 步骤；`go mod tidy`；双 tag lint + CI 全绿。
  - 验收：`grep -rn "repo/sqlc" backend` 为空（按 import 路径判断，不依赖别名）；conformance harness 已迁到存活包；e2e 编译通过；删除 PG `legacy` subtest 前确认 Users/OAuth/tx 的 `bun` 用例仍绿；覆盖率按 CI 实测重估，不得静默降门槛。
  - 落地：`go mod tidy` 零 diff（pgxpool 仍经 `testutil/integration` 保留）；本地覆盖率 65.0%（门槛仍 55%）；CI run 48240666238 五个 job 全绿，integration 已实跑 bun-only pgharness。遗留：`000002_*.up.sql` 首行注释为历史产物（迁移不可改，已在 todo-module 示例页注明）；pgharness 的 DSN-only 评估留到 T3-3。
- [x] **T2-7（P1）raw SQL 台账收尾**：范围收敛到 bunstore + test-only upsert；删除 legacy 行；复核命令更新。
  - 落地：删除 PG legacy 小节（`sqlc/query/*`、`pg/todo_repo.go`）、Legacy Audit 行、Legacy 方言差异汇总与失效复核命令；新增 `NewRaw` 零逃逸复核；MySQL legacy 仅留一行现状说明（T3-7 删除实现时移除）。三条复核命令均按新路径实测可跑。
- [x] **T2-8（P2）单池后重估 N-8**：审计与用户更新此时在同一个 `bun.DB` 上，重新评估「变更 + 审计同事务」的成本；若需改 `repo.Storage` 契约则回到 ADR，不夹带进迁移。
  - 结论（记于 ADR 0002 修订）：bunstore 侧机制便宜——事务内 `Store` 可按 tx 构造任意 repo，`UpdateRole`/`UpdateStatus` 已能复用外层事务；但落地需（a）新增事务运行器接口（`repo.Storage` 契约级变更，先 ADR）、（b）手写 MySQL 第二份实现（T3-4 即删；MySQL 侧还需把死锁重试上移到外层运行器，闭包须保持纯 DB）、（c）审计失败转 fail-closed 的行为决策。决定推迟到 T3-4 后以单一 bun 实现立项；过渡期如需收紧，先加 `admin_audit_write_failed_total` 指标 + 告警。同事务会顺带修复 service 在事务外读 before 快照的竞态。（2026-12-10 已立 [ADR 0003](../adr/0003-n8-audit-same-tx.md)，实施见 N8-1。）
- **Phase 2 收口（2026-12-09）**：CI run 48240666238 五个 job 全绿，本地覆盖率 65%（CI 门槛 55% 未降）；G2/G3 通过。G2 的 `legacy` 子测试在 T2-3 满足后随 T2-6 删除实现而移除——T2-6 起 PG conformance 只跑 `bun`，回看 G2 时勿以为 `legacy` 仍在跑；G3 的 sqlc 零消费者删除已完成。

## Phase 3：MySQL 单实现 + 正式支持门槛

- [x] **T3-1（P0）方言 spike（时间盒 1 天，硬门禁）**：按台账方言表验证 bun `mysqldialect`：客户端 UUID、无 `RETURNING` 的插入/回查、UUID 扫描、`CURRENT_TIMESTAMP(6)`、JSON 类型/读写、`ILIKE`→`LIKE`、1062 归一、LastAdmin 死锁/隔离、借用连接的 Close 语义。
  - 同时验证 **id 与零值**：MySQL 的 users/user_oauth/todos/admin_audit_logs 主键都无库默认；若 bun 把零值 UUID 写进 INSERT，会得到全零主键。必须确认客户端 UUID 显式写入与回查。
  - 同时验证 **UPDATE 0 行受影响 ≠ 不存在**：legacy 的 users/todos 更新都是「Exec 后回查」，只有 CAS 用 `RowsAffected`；值未变化的 no-op 更新必须返回行，而不是 `ErrNotFound`。
  - 同时验证 **JSON `type:` tag 的 MySQL 侧**：PG 侧 T2-1 已实测该 tag 参与 DML 编码（模型用 `json.RawMessage` 透传，见台账）；T3-1 确认 `mysqldialect` 对 `type:json/jsonb` 的内联格式化与 tag 值适用性。验收不只看 `AppendJSON` 是否存在，还要验**转义正确性**——含单引号、反斜杠、控制字符的 JSON 值各写一条，读回文本与 PG 落库一致（`exists ≠ escape correctness`）；若需方言模型接缝，记录方案后再进 T3-2。
  - 验收：每项 pass/fail 有测试或命令证据；任一门禁失败即停止，记录后回到 ADR 决策。
  - **落地（2026-12-10，本机临时 MySQL 8.4 实例；临时 integration 测试证据采集后已删除）：九项全部 pass。**
    - 客户端 UUID / 无 `RETURNING`：生成 SQL 为 `INSERT INTO users (...) VALUES ('<uuid>', ...)`；`CHAR(36)` 中即 UUID 文本，`uuid.UUID` 扫描回读一致，库默认 `status`、`created_at`（UTC 读回）正常。
    - 零值 UUID：DB **不拒绝**全零主键（静默落库）→ 不变量只能靠构造侧；已核实 bunstore 四个 Create 均在行构造时 `uuid.New()`。
    - UPDATE no-op：MySQL `RowsAffected` 是 changed-rows，`SET title = title` 返回 0 而行仍在 → 「Exec 后回查」是硬要求；`CURRENT_TIMESTAMP(6)` 微秒增量实测。
    - JSON 转义：单引号/反斜杠/`\n`/`\t`/NUL/双引号/unicode/组合共 7 组写读语义一致（`JSON_UNQUOTE(JSON_EXTRACT(...))` 与 bun Scan 两路各自验证）。**硬前置：`sql_mode` 不得含 `NO_BACKSLASH_ESCAPES`**（`AppendJSON`/`AppendString` 的转义都依赖默认反斜杠 mode；坏 mode 会静默写坏含反斜杠的字符串入参）→ T3-2 在 `factory.Open` 的 MySQL 分支做 DB 往返校验（`mysqlDialect()` 纯构造器无 DB 访问，不承担），fail-fast。`nil` `json.RawMessage` 落 JSON null（`JSON_TYPE='NULL'`），不落 SQL NULL。
    - 大小写：`email`/`phone`/`nickname` 为 ci 排序规则（`=`/`LIKE` 大小写不敏感），`password_hash`/`role`/`status`/`provider`/`open_id` 为 `_bin`（大小写敏感）。注意 ci 排序规则同时 **accent-insensitive + PAD SPACE**，比 PG `lower()` 更宽（重音变体视为同一邮箱、尾随空格被忽略；`_bin` 也 PAD SPACE）——该差异为 legacy 既有，T3-2 决策保留 ci 并登记（台账「排序规则语义差」行）。
    - 1062：bun Exec 原样保留 `*mysql.MySQLError`（users.phone 与 (provider,open_id) 唯一键均验证）→ 归一可直接 `errors.As`。
    - 死锁/隔离：`RunInTx(LevelReadCommitted)` 实际生效（探针 `innodb_trx.trx_isolation_level='READ COMMITTED'`；`@@transaction_isolation` 是会话变量，驱动 `SET TRANSACTION ... LEVEL` 只作用下一事务，**不能拿它做探针**）；`FOR UPDATE` 阻塞实测；锁序反转稳定产生一次 1213，重试闭包成功后成功（重试=每次尝试新建 tx）。
    - 借用 Close：`bun.DB.Close()` 关闭共享 `*sql.DB` → `NewBorrowed` 的 Close no-op 守卫必要。
    - 接缝结论：**不需要方言模型接缝**（JSON 模型两方言一致）；T3-2 仅在 `factory.Open` 的 MySQL 分支新增 `sql_mode` 校验（DB 往返），不进模型。
    - 可回放证据：`scripts/spike-mysql.sql`（一次性库自建自删，期望值内联；`mysql --default-character-set=utf8mb4 -h127.0.0.1 -u root < scripts/spike-mysql.sql`）。关键断言：`sql_mode` 门禁 → `PASS`；真实变更 `ROW_COUNT()=1`、同值再更 `=0` 且 `COUNT(*)=1`；零值 UUID INSERT 成功并回读全零串；JSON 三组 bun 内联形态 `JSON_UNQUOTE` 回读相等、`JSON_TYPE('null')='NULL'` 且非 SQL NULL；ci `josé=jose`、`'a '='a'`，`_bin` `ABC≠abc` 但 `'a '='a'`（PAD SPACE 对 `_bin` 同样生效）。布局注意：mysql 客户端把独立注释行当独立语句发送、会重置 `ROW_COUNT()`——断言必须紧贴写入语句（脚本头已注明）。
- [x] **T3-2（P1）实现 MySQL 方言分支**：插入/回查、`email = ?`、过滤器 `LIKE`、`CURRENT_TIMESTAMP(6)`、错误映射加 1062、显式 INSERT 列、JSON 类型/读回 cast；更新路径保持「Exec 后回查」，不拿 `RowsAffected` 判 not found。
  - users/OAuth/Todos/Audit 全部走客户端 UUID + 显式列（ADR 0002 决策 3；PG 侧已由 T2-0 统一，不再依赖库默认）。
  - LastAdmin 死锁：以 legacy `retryOnDeadlock` 为 oracle——只重试 1213，不重试 1205；保持 `LevelReadCommitted`；PG 路径不重试。用 dialect 策略文件承载，不在 `withAdminTx` 内堆 `if driver == mysql`。
  - sql_mode 前置：在 `factory.Open` 的 MySQL 分支做一次 DB 往返校验 `@@sql_mode` 不含 `NO_BACKSLASH_ESCAPES`（`AppendJSON`/`AppendString` 的转义依赖默认反斜杠 mode；不满足即返回错误，不降级）。`mysqlDialect()` 是纯构造器、无 DB 访问，不承担该检查；只查这一项（`ANSI_QUOTES` 等不影响 appender）。
  - 排序规则口径：**保留 ci**（`email = ?`/`LIKE` 与 legacy 及存量唯一索引一致；`lower(?) + COLLATE utf8mb4_bin` 会改唯一性口径与存量数据，否决）。accent-insensitive + PAD SPACE 与 PG `lower()` 的差异登记于台账，conformance 抓不到，证据 `scripts/spike-mysql.sql` 第 4 节。
  - 1213 重试经 `runTx` 覆盖其全部使用方（`WithUserOAuthTx` + `withAdminTx`），不拆 `runAdminTx`：回调必须无 DB 外副作用。唯一生产调用方 login.go 的回调已核实为纯 DB（建 user + 绑 OAuth），重试安全；legacy MySQL 的 `WithUserOAuthTx` 不重试，bun 起统一重试属于接受的行为升级，须在 T3-2 实现说明里记录该差异。
  - 落地（2026-12-10）：
    - 新增 [dialect_mysql.go](../../backend/internal/repo/bunstore/dialect_mysql.go)（`MySQL()`）：1062 归一（`*mysql.MySQLError`）；`runTx` = `RunInTx` READ COMMITTED + 仅 1213 整事务重试（3 次、线性 10ms，镜像 legacy `retryOnDeadlock`；1205 与普通错误不重试，ctx 取消中止）；`updatedAtExpr=CURRENT_TIMESTAMP(6)`；`likeOp=LIKE`；`ciEqCond` 裸 `col = ?`（不包 `lower()`，保住唯一索引命中）。插入/回查、显式列、JSON cast 由 T2-0..T2-2 共享实现承载（T3-1 已验证 MySQL 行为），本阶段零共享代码改动。
    - `factory.Open` MySQL 分支新增 `verifyMySQLSessionMode`：`SELECT @@sql_mode` DB 往返，含 `NO_BACKSLASH_ESCAPES` 即关句柄、拒绝启动；仅此一项。该守卫在 T3-4 切换前已作用于 legacy 启动路径（坏 mode 部署提前失败，属预期 fail-fast）；运维侧提示已同步至 [deploy.md](../deploy.md) MySQL 章节「升级提示」。
    - 1213 重试经 `runTx` 同时覆盖 `WithUserOAuthTx`（legacy MySQL 该路径不重试，属接受的行为升级；login.go 回调纯 DB 已核实）——差异记录于 ADR 0002「后果」。
    - 验证（本地）：单测钉住方言片段与 1062/1213/1205 分类 + 重试辅助函数（重试至成功/耗尽、1205 与普通错误直达、ctx 取消中止）；临时 MySQL 8.4 实例（证据后删除）实测守卫两分支（默认 mode 放行；DSN 注入 `NO_BACKSLASH_ESCAPES` 拒绝）+ `bun.NewDB` + `NewBorrowed(MySQL())` 装配 + 空事务经 `runTx` 成功；gofmt/build/vet(`-tags=integration`)/unit/lint 双模式全绿。
    - CI 验证：run 48468120013（`71fedd7`）五个 job 全绿；`TestFactoryMySQL` 的守卫失败分支（DSN `sql_mode` 参数注入）已在 integration job 实跑，默认放行由同用例的既有 Open 覆盖。
- [x] **T3-3（P1）MySQL conformance 增加 `bun` subtest**：共享 `*sql.DB` 由 legacy（`repo.Storage`，负责关闭）持有，`bun.NewDB` 包同一句柄后调用 `NewBorrowed(db *bun.DB, d Dialect)`；断言借用方 Close 不关闭共享句柄（由 harness/持有方关闭一次，避免双重关闭）。harness 位置按 ADR 0002 决策 4 落 `internal/repo/conformance/mysqlharness`，沿用 T1-3 的套件入口拆分/可选夹具。
  - 落地（2026-12-10）：
    - 新增 [mysqlharness/main_test.go](../../backend/internal/repo/conformance/mysqlharness/main_test.go)：`TestMain` 经 `store.NewMySQL` 建共享 `*sql.DB`；legacy `NewStore(db)` 持有并唯一一次 `Close`，bun 侧 `NewBorrowed(bun.NewDB(db, mysqldialect.New()), MySQL())` 借用同一句柄且从不 Close 包装器。并发夹具沿用 legacy 版：`blockConformanceUsers`（独立事务 FOR UPDATE 双行）、`pollLockWaiters`（performance_schema + AdminDSN root：应用账号无 PROCESS 权限）、`mysqlColumnText`（`CAST(col AS CHAR)`）。
    - [conformance_test.go](../../backend/internal/repo/conformance/mysqlharness/conformance_test.go)：`legacy`/`bun` 双 subtest 跑全量套件；bun subtest 末尾 `testBun.Close()` 后要求 `testDB.PingContext` 成功——借用方 Close 不关共享句柄（T3-3 验收断言）。
    - 删除 `internal/repo/mysql/conformance_integration_test.go`（套件调用迁入 harness）；mysql 实现包的 TestMain 与迁移/upsert 驱动特化测试保留至 T3-7。套件包注释同步为「PG（bun）与 MySQL（legacy + bun）」。
    - CI `mysql-integration` 步骤与 Makefile `test-integration` 增加 `./internal/repo/conformance/mysqlharness/...`。
    - T2-6 挂账的 pgharness DSN-only 评估结论：`testutil/integration.Postgres.Pool`（pgxpool）已无调用方，字段与创建/关闭逻辑一并删除，harness 一律自开 `*sql.DB`；`go mod tidy` 零 diff（pgx/v5 仍为 stdlib 驱动所需）。
    - 验证（本地，无 Docker）：临时 MySQL 8.4 实例（证据后删除）以 scratch 包复刻 harness（同一 TestMain 逻辑与夹具，仅 DSN 来源换成环境变量）双跑 28 用例 × 2 全 PASS，含 LastAdmin 并发 1213 重试路径与 performance_schema 等锁轮询；bun subtest 的 Close 后 Ping 断言通过；gofmt/build/vet(`-tags=integration`)/unit/lint 双模式全绿。容器版 harness 本体由 CI `mysql-integration` 实跑。
    - CI 验证：run 48471861044（`4c79263`）五个 job 全绿；integration job 的 `Integration tests (mysql repo layer)` 步骤实跑 `mysqlharness`（容器内 legacy + bun 双 subtest，含借用方 Close 后 Ping 断言）。
    - P3 评审修正（`4c79263`）：admin 连接改由 TestMain 打开/关闭（Ping 失败即终止），`pollLockWaiters` 常驻复用；TestMain 末尾显式 `testBun.Close()` 注释 no-op 语义；pgharness 删除已删 `Pool` 的过期注释。
- [x] **T3-4（P1）工厂 MySQL 切 bunstore**：删除手写 mysql 生产实现后，由 bun `New` 拥有 `store.NewMySQL` 返回的句柄（生产直接 `New` 拥有句柄；`NewBorrowed` 仅测试）；mysql 包的迁移/parity 测试保留到确认不再需要。
  - 落地（2026-12-10）：
    - `factory.Open` MySQL 分支提取 `openMySQL`（与 `openPostgres` 对称）：`store.NewMySQL` → `verifyMySQLSessionMode` → `bun.NewDB(mysqldialect.New())` → `bunstore.New(..., MySQL())`；句柄由 `bunstore.New` 拥有，`DB.Close` → `Store.Close` 关闭共享池，守卫失败路径先关句柄再返回错误。`factory` 不再 import `repo/mysql`——手写实现退出生产装配，但文件与驱动特化测试保留为引擎 oracle（D5：删除须在 T3-3/T3-5 绿后，归 T3-7）。
    - `internal/app/app.go` 的 `database_sql_*` collector `impl` label 取值统一为 `bun`（删除 MySQL=`legacy` 分支；label 本身按 T2-5 决策保留）；[metrics.md](../metrics.md) 同步。
    - `TestFactoryMySQL` 增加 `*bunstore.Store` 类型断言（T3-4 验收：MySQL 生产装配与 PG 同实现）；sql_mode 守卫失败分支与 `Close` 后 Ping 报错断言保留。README/architecture 的「MySQL 手写 SQL 生产实现」表述同步为 bunstore。
    - ADR 0002 修订条目记录本步（生产 `New` 拥有句柄、`impl` 统一、oracle 保留至 T3-7）。
    - 验证（本地，无 Docker）：临时 MySQL 8.4 实例（证据后删除）经 `factory.Open` 实测：`Storage` 类型为 `*bunstore.Store`、`MaxOpenConnections=3`、`Users().Create` → `GetByID` 读回（默认 `status=active`、email 一致）、`Close` 后 `SQLDB.PingContext` 报错（证明 `New` 拥有句柄）、DSN 注入 `NO_BACKSLASH_ESCAPES` 拒绝启动；gofmt/build/vet(`-tags=integration`)/unit/lint 双模式全绿。
    - CI 验证：run 48473236670（`ef0b6e9`）五个 job 全绿；integration job 的 `Integration tests (repo factory / MySQL)` 步骤实跑 `TestFactoryMySQL`（`*bunstore.Store` 断言 + sql_mode 守卫失败分支），`Integration tests (mysql repo layer)` 继续覆盖 mysqlharness 双跑。
- [x] **T3-5（P0，正式支持门槛）MySQL app/e2e**：app 启动/ready/shutdown + 现有 HTTP e2e（auth/todos/admin/OAuth）在 MySQL+Redis 上跑通；新增 CI job 或参数化 driver。
  - 若延期，README/能力矩阵不得出现「正式支持」表述；只能写「测试目标」。
  - 落地（2026-12-10）：
    - e2e driver 参数化：`E2E_DB_DRIVER`（默认 postgres）选择 `integration.StartMySQL`/`StartPostgres`，`testConfig` 显式设 `DBDriver`；MySQL 复用 `StartMySQL` 已归一化的 DSN（`config.NormalizeMySQLDSN` 在容器启动时完成；e2e 直构 `Config` 会旁路 `config.Load` 的归一，依赖该保证并在 TestMain 注释写明）。
    - 审计直查断言去 PG 专有语法：`assertAdminAudit` 按驱动选择 `::text`+`$N`（PG）或 `CAST ... AS CHAR`+`?`（MySQL）；JSON 单键文本格式（`{"role": "user"}`）沿用 T1-1 conformance 在 MySQL 8.4 的实测结论。
    - app 启动链双驱动：`TestNew_StartupHealthCheckAndShutdown` 的 postgres/mysql 两个 subtest 共用 `testAppStartupChain`（/health、/ready、Redis 故障 503、Shutdown 后 SQLDB 与 Redis 均关闭），两引擎都断言 `DB_MAX_CONNS=1` 可启动。
    - CI 新增独立 job `E2E (MySQL)`（5 → 6 个 job）：同一 e2e 二进制置 `E2E_DB_DRIVER=mysql`，迁移由 `StartMySQL` 应用；PG 的 e2e step 不变。
    - 验证（本地，无 Docker）：临时 MySQL 8.4 + PG16（证据后删除）经 scratch 复刻跑通 app 启动链，两引擎各 4/4 subtest；MySQL 审计直查方言探针（CAST 文本格式、`?` 绑定、SQL NULL 与 JSON null 区分）通过；gofmt/build/vet(`-tags=integration`)/unit/lint 双模式全绿。完整 HTTP e2e 需 Docker + 真实 Redis，本地无 redis-server，由 CI `E2E (MySQL)` job 实跑。
    - CI 验证：run 48475866697（`a5a487c`）6 个 job 全绿（首次出现 `E2E (MySQL)` job）；integration job 的 app 启动步骤双驱动 subtest（postgres/mysql）通过，`E2E (MySQL)` job 在 MySQL+Redis 容器上实跑全量 HTTP e2e（auth/todos/admin/OAuth，含审计直查 MySQL 方言断言）。
- [x] **T3-6（P1）MySQL 语句超时（P1-5 遗留）**：评估 `max_execution_time`（按文档仅只读 SELECT）或明确「不支持」；若实现，加集成断言（如 `SELECT SLEEP` 返回 3024）；文档写清限制。
  - 若复用 T3-1 的 `innodb_trx` 探针：需 PROCESS 权限（T3-1 spike 用 root；`StartMySQL` 的 app 用户未授，须走 AdminDSN 或补授）。
  - spike 必须覆盖边界：（a）`SELECT ... FOR UPDATE`（LastAdmin 守卫的锁定读）是否受 `max_execution_time` 约束——按文档预计不受；（b）锁等待兜底是 `innodb_lock_wait_timeout`（默认 50s）；（c）请求级 ctx 取消时驱动会关闭底层连接，但服务端阻塞在锁等待后对断连的感知与锁释放时点需实测。这三点决定「DML 靠请求级 timeout」能否算闭环。
  - 落地（2026-12-10）：
    - 结论：实现（非「不支持」）。`store.NewMySQL` 解析 DSN 后经 `applyMySQLStatementTimeout` 注入两个会话参数：`max_execution_time`（毫秒；正超时下限 1ms）与 `innodb_lock_wait_timeout`（`ceil` 到秒、最少 1s）；`DB_STATEMENT_TIMEOUT=0` 不设置（沿用库默认：不限 / 50s）。factory `Options.StatementTimeout` 的「仅 PostgreSQL 生效」注释废止，两驱动同预算下发（PG `statement_timeout` 语义不变）。
    - 边界实测（MySQL 8.4.13 + AdminDSN 的 `innodb_trx`/`processlist` 探针，临时实例）：（a）**锁定读受约束**——`SELECT ... FOR UPDATE` 的锁等待在 400ms 预算下 404ms 报 3024，早于 2s 的锁等待超时（推翻上方「预计不受」；实测与文档「read-only SELECT」定义一致），LastAdmin 锁定读因此有服务端上限；（b）DML 不受约束——被锁 `UPDATE` 由 `innodb_lock_wait_timeout` 兜底（2s 报 1205），非锁型慢 DML 正常完成（SLEEP 0.6s 不报错）；（c）ctx 取消——驱动 `cancel`→`cleanup` 关闭 TCP 连接后调用方 ~500ms 即返回，但服务端线程继续阻塞：6s 锁等待预算下幻影事务到 ~6.1s 才消失（期间 `innodb_trx` 有行、processlist `updating`）；若持锁方在期间释放，已取消请求的 `UPDATE` 照常执行并**提交**（实测 v 0→1，随后写结果失败线程退出）。故「DML 靠请求级 timeout」只在客户端侧闭环（调用方及时返回），服务端执行/提交不在取消语义内；服务端锁等待上限靠本步参数，非锁型长 DML 仍无上限（登记为限制）。
    - 断言取舍：`SLEEP()`/`BENCHMARK()` 会吸收中断（返回 1/0、err nil，不报 3024），不能作探针；集成断言改用 8000×8000 cross join 扫描。`TestFactoryMySQL`（`StatementTimeout=250ms`）增加三条边界断言：扫描 SELECT→3024、锁定读锁等待→3024、被锁 DML→1205@~1s（`ceil(250ms)=1s` 锁等待；若被 `max_execution_time` 抢先会是 3024@250ms）。`store` 增加 `applyMySQLStatementTimeout` 纯函数单测（毫秒取整、秒向上取整、0/负值不设置、保留既有 Params）。
    - 文档：[env-vars.md](../env-vars.md)（配置语义 + DML/ctx 取消边界）、[deploy.md](../deploy.md) 映射表、`.env.example`、ADR 0002 修订与「待验证」T3-6 段同步。
    - 验证（本地，无 Docker）：临时 MySQL 8.4.13 经 `factory.Open` 实测会话变量 250/1、cross join 3024@250ms、锁定读 3024@252ms、被锁 DML 1205@1.004s；gofmt/build/vet(`-tags=integration`)/unit/lint 双模式全绿（scratch 探针包在证据后删除）。
    - CI 验证：run 48479010452（`d0064fd`）6 个 job 全绿；integration job 的 `Integration tests (repo factory / MySQL)` 步骤实跑三条边界断言（3024 扫描读 / 3024 锁定读 / 1205 被锁 DML），并覆盖修订后的 `holdRowLock`（`db.BeginTx` + cleanup 显式 `Rollback`，不依赖池关闭兜底——pinned go-sql-driver `ResetSession` 不回滚残留事务）。
- [x] **T3-7（P2）清理 mysql 手写实现与驱动特化测试**：删除生产实现与对应集成测试；dbparity 保持原处；迁移升级回放与 upsert 探针保留，迁入 `conformance/mysqlharness`（ADR 0002 决策 4）。
  - 落地（2026-12-10）：
    - 删除 `backend/internal/repo/mysql`（生产实现 + 集成测试）。原 23 个驱动特化用例中 20 个已被共享 conformance 语义覆盖，随包删除（D5 关闭：T3-3/T3-5 已绿）。
    - 迁入 `conformance/mysqlharness`：迁移升级回放（`migrations_test.go`，3 个用例 + 黄金表路径同步，`testMigrationDSN` 由 harness 从 `StartMySQL` 的 `MigrationDSN` 注入）、bun upsert 探针（`upsert_test.go`）。
    - 超出字面「只留迁移/upsert」的保留项：conformance 包注释明确委托给驱动包的 3 个引擎细节断言（`TestTimestampsUseUTC`/`TestCheckConstraints`/`TestIdentityCaseSensitivity`）迁为 `engine_details_test.go`，跑在 bun 单实现上——直接删除会让这些行为静默失去测试。
    - harness 收敛为 bun 单实现：TestMain 不再构造 legacy Store，harness 拥有共享句柄与 bun 句柄（`NewBorrowed` + 单次 `testBunDB.Close`）；conformance 从 legacy+bun 双跑收敛为仅 `bun`；借用方 Close 语义仍由 bunstore 单测（`ownsDB`）锁定。
    - 工具链：CI `mysql-integration` 步骤与 Makefile `test-integration` 只跑 mysqlharness；`constraints_test` 移除指向已删包的合成用例（子包禁令由通用规则覆盖）。
    - 文档：[db-raw-sql-ledger.md](../db-raw-sql-ledger.md)（legacy 段落删除、upsert 探针新路径）、examples 与[技术学习指南](../tech-learning-guide.md)的「MySQL 手写」表述、ADR 0002 修订。
    - 验证（本地，无 Docker）：临时 MySQL 8.4.13 上以 scratch 包原样复制 harness 四个测试文件（仅替换 TestMain 为 env DSN + `NormalizeMySQLDSN`，证据后删除）实测：conformance `bun` 全量（Users/OAuth/tx/Todos/Audit）PASS、3 个引擎细节断言 PASS、迁移回放 3 用例 PASS、upsert 探针 PASS；gofmt/build/vet(`-tags=integration`)/unit/lint 双模式全绿。（scratch 首跑因 DSN 缺 `time_zone` 出现 8h 漂移——真实 harness 由 `NormalizeMySQLDSN` 保证，非代码缺陷。）
    - P3 评审补充（同一批提交）：[db-abstraction-research.md](db-abstraction-research.md) 补「现状基线已过期」banner（`92cf212`，其链接随删除失效；brief 原有同款）；`TestCheckConstraints` 增加 MySQL 3819 错误码断言（原版仅 `err != nil`，`wrapErr` 对 3819 原样透出、`errors.As` 可达，一次性 8.4.13 实测）、固定号码改 `uniquePhone()` 使 `-count=2` 不再撞唯一键、迁移回放文件头注明 dirty 状态提示（`86c41e7`）。
    - CI 验证：run 48481023233（`86c41e7`）6 个 job 全绿；`Integration tests (mysql conformance)` 步骤首次以 bun 单实现实跑（conformance 全量 + 引擎细节 + 迁移回放 + upsert），`E2E (MySQL)`/backend/lint/vuln/Docker image 同批通过。

## Phase 4：迁移标准化（Phase D，独立立项）

- [x] **T4-1（P2）Atlas 声明式 schema + drift check**：PG/MySQL 双版生成；golang-migrate 继续执行；custom migration 明确标注不参与生成。
  - 落地（2026-12-10）：
    - 新增 [backend/schema/](../../backend/schema/README.md)：`postgres.sql` / `mysql.sql` 声明「迁移链在 HEAD 的期望结构」（由 HEAD 库 `atlas schema inspect` 生成基线，文件头注明维护方式）；README 维护流程 + **手写迁移清单**（PG `000005`/`000007`、MySQL `000002`/`000003`/`000005` 不参与生成；含结构变更的手写迁移必须同步声明）。
    - 漂移检查选型：`atlas schema diff`（真实 golang-migrate 回放库 ↔ 声明），**不用** `atlas migrate diff`——后者对 golang-migrate 目录的回放按分号拆分语句，MySQL `000002`/`000003`/`000005` 的临时存储过程会被拆坏（v1.4.0 实测 1064）；因此也不引入 `atlas.sum`，迁移不可变仍由基线 tag 闸门保证（语义强于 sum：sum 无法发现「改历史文件后重新 hash」）。
    - 脚本：[atlas-drift.sh](../../scripts/atlas-drift.sh)（双引擎；`schema diff` 退出码恒 0，按输出判定漂移）、[atlas-gen.sh](../../scripts/atlas-gen.sh)（声明 → 下一六位序号的 up/down；up = 库→声明，down = 声明→库；双向都用 `--exclude` 过滤 `schema_migrations`）；Makefile 增 `schema-drift` / `schema-gen`。
    - CI：`migrations.yml` 新增 `drift` job（PG 16 + MySQL 8.4 service；`migrate up` 真实回放后比对；Atlas `ATLAS_VERSION` 单一来源 + 分发源 sha256 校验）；workflow 路径触发补 `backend/schema/**` 与两个脚本。
    - 文档：deploy.md「声明式 schema 与漂移检查」；schema README 记录「与 dbparity 互补，互不替代」。
    - 验证（本地，无 Docker）：一次性 PG16 + MySQL 8.4.13（golang-migrate v4.17.0 回放至 HEAD）上双引擎零漂移；负向探针——声明多一个索引即红并打印去向语句、纯数据 `UPDATE` 不触发；生成探针双引擎——声明加列 → `make schema-gen` 产出 `ADD COLUMN`/`DROP COLUMN` 双向文件（序号接续 000009/000006）→ 应用到干净库 `migrate up` 生效、`down 1` 回滚；探针迁移应用到 HEAD 库后 drift 仍绿（声明与迁移链一致态）；`bash -n` 与 `make schema-drift` 入口验证通过。
    - 评审修订（本地，待推送）：**P1**——CI 原先把 golang-migrate 的 `tcp(...)` 形式 URL 直接喂给 Atlas，`atlas schema diff` 的 URL 解析会 `invalid port ":3306)" after host`（v1.4.0 二进制实测复现），拆分 `MYSQL_MIGRATE_URL`（migrate 专用）与 `MYSQL_URL`（Atlas host:port 形式），脚本头/README/deploy 三处注明两种形式不可混用；**P3**——`atlas-gen.sh` 目标文件已存在即拒绝（防序号算错/并发覆盖已发布迁移）、两个本地脚本对比 `atlas version` 与 `ATLAS_VERSION` 不一致时警告（漂移判定依赖固定文案）、漂移输出中 `Warning:` 行加 `[警告]` 前缀与变更语句区分（仍 fail-closed）。
    - CI 验证：「Migrations」run 48485788112（`4a96fa6`）`drift` / `immutable` / `upgrade` 全绿——`drift` job 首次真实运行（双引擎 `migrate up` 回放后 `atlas schema diff` 零漂移，URL 拆分修复经 CI 证实）；`ci.yml` run 48485788100 六 job 全绿。
- [x] **T4-2（P2）文档与承诺收口**：README「选择数据库」章节、能力矩阵（实测支持/协议兼容/明确不支持）、《新增一种方言》runbook；MySQL 支持表述与 CI 矩阵一致；T3-5 未绿前只写测试目标。同时全量审计 service 是否存在依赖「请求超时即 DB 已回滚」的逻辑（MySQL 的 ctx 取消只断客户端连接、被取消的 DML 仍可能提交，PG 无此行为；边界见 [env-vars.md](../env-vars.md)）——有则写入能力矩阵限制项。
  - 落地（2026-12-10）：
    - README 新增「选择数据库」小节：`DB_DRIVER` 双引擎共用同一代码路径；**MySQL「正式支持」措辞收口**（G4 证据：conformance 双跑 run 48481023233、`E2E (MySQL)` run 48475866697、语句超时 run 48479010452；证据指针留在本文档，README 只链本文档不写死 run id）；能力矩阵三档（实测支持 PG16/MySQL8.4、协议兼容 Redis 协议、明确不支持 MongoDB/嵌入式 KV/其余 SQL 方言）；MySQL 限制项两条（超时语义、collation 口径）。
    - 新增 [add-dialect.md](../add-dialect.md) runbook：运行时（驱动/DSN 归一化/会话校验/方言策略/单池/超时映射）→ 迁移与声明 → 门禁与测试（dbparity/harness 三入口/CI 双 job/引擎细节）→ 文档收口；「正式支持」验收口径与 MySQL G4 对齐，附成本提示（每种方言的长期对称成本）。
    - 「请求超时即 DB 已回滚」审计（全量 grep `ctx.Err()/DeadlineExceeded/Canceled` 并逐点核实写路径）：service/http 层唯一使用 ctx 错误的是 timeout 中间件（未写响应且 DeadlineExceeded → 504）；显式补偿仅有 sendcode 的 Redis 键回滚（`context.WithoutCancel` + 2s 独立预算，注释记录「沿用请求 ctx 的回滚在超时路径从未生效」的旧缺陷）；admin `recordAudit` 失败不回滚角色/状态变更、user 改密后吊销失败不回滚密码（均显式注释，并把 `sessions_revoked` 暴露给调用方）——**结论：无服务依赖「超时即回滚」假设**；该边界作为 MySQL 限制项写入能力矩阵（README）并已在 env-vars 有实测记录。
      > 注（2026-12-12）：本条中的「admin `recordAudit` 失败不回滚角色/状态变更」**已过时**——审计已改为同事务 fail-closed，
      > 审计写失败即回滚业务变更并返回 500，见 [ADR 0003](../adr/0003-n8-audit-same-tx.md) 与 [architecture.md](../architecture.md)；
      > 「user 改密后吊销失败不回滚密码」仍成立。
    - README 精度修订：golang-migrate 安装补 `mysql` 构建标签；分层表与 `/ready` 表述改为「按 `DB_DRIVER`」。
    - 评审修订：措辞精度——「同构」改为「结构对齐，类型/排序规则按引擎适配」（UUID ↔ `CHAR(36)` 等，且避免与 collation 限制矛盾）、MySQL 正式支持限定 8.4 并注明 8.0/MariaDB 未经 CI 验证；runbook 补执行细节——`factory.Driver*` 常量与 e2e `switch` 枚举需同步扩展（否则新驱动被判 unsupported）、`repo.Storage`/service/OpenAPI 不得为方言改动；README 的 migrate 安装钉 `@v4.17.0` 与 CI/docker-compose 一致。
    - CI 验证：`ci.yml` run 48487399753（`5b62855`）六 job 全绿（docs-only 推送只触发 ci.yml，`Migrations` 按路径过滤未触发，符合设计）。
- [x] **T4-3（P2）治理遗留（非阻塞，不与迁移混做）**：P2-12 `LIKE '%kw%'` + OFFSET、P2-13 `oauth.wechat.app_secret` 零消费；N-8 的过渡期可观测性（`admin_audit_write_failed_total`）可在此先行，同事务本体见 T2-8（T3-4 后立项）。
  - 落地（2026-12-10）：
    - P2-13 选「删键」而非实现 code→token（`7d97767`）：微信登录实际只走 `access_token + open_id`（`sns/userinfo`），零消费的预留键让生产误以为填了即生效。配置结构、`envBindings`（`OAUTH_WECHAT_APP_SECRET`）、`base.yaml`/`production.yaml`/`local.yaml.example`/`.env.example`/k8s `secret.example.yaml`、oauth/env-vars 文档全部移除；`docs/oauth.md` 明示不支持 code→token、接入需自行实现并新增配置键。`config/envdocs_test.go` 的绑定-文档双向比对随删随绿。
    - N-8 过渡指标（`d631d1b`）：`admin_audit_write_failed_total{reason="invalid_actor"|"create_failed"}`，admin service 经 `AuditObserver` 注入（metrics 关闭传 nil、业务无感），`recordAudit` 两条失败路径（操作者 ID 解析失败被跳过 / 审计入库失败）均上报；`docs/metrics.md` 增审计小节 + `for: 10m` 告警示例与「按日志补录」处置段（单次失败不触发告警但仍须补录）。同事务（fail-closed）本体仍归 T2-8。
    - P2-12 定界（`42b7463` + 评审 `c7ac1ec`）：搜索/分页结构不改；`pkg/pagination` 增 `MaxPage=10000`（沿用 page_size 的 clamp+回显约定，最深 OFFSET ≈ `(10000-1)×100` 行，只防跑飞、不解决线性变慢），OpenAPI 两个列表端点 `page` 补 `maximum: 10000`；admin 示例文档新增「规模边界与增长路径」——双顺序扫描成本模型、EXPLAIN ANALYZE 实测方法、三步增长路径（前缀匹配+表达式索引 → `(created_at, id)` keyset → pg_trgm/FULLTEXT）；todo 示例同步上限语义。
    - CODE_REVIEW 同步判定：P2-13 已修复（删除路径）、N-8 部分修复（过渡观测已落，同事务待 T2-8）、P2-12 已定界（接受现状）；7.6 处理顺序同步更新。
    - 验证（本地，无 Docker）：gofmt/build/`go test ./...`/lint 双 tag/`go vet -tags=integration`/`make openapi-check` 全绿；新增 `TestParseQueryCapsPage`、`TestObserveAuditWriteFailed` 与审计失败 observer 两用例（含 invalid_actor 路径）。
    - 评审修订（`9742d80`）：deploy.md 补 `OAUTH_WECHAT_APP_SECRET` 升级提示（旧键可安全删除：加载按显式键名读取，不读不报错）；metrics.md 告警 `for: 10m` 示例与处置段分离单次/持续失败语义；`recordAudit` 的 `s.audit == nil` 注释标明「显式未启用审计」而非丢数据。
    - CI 验证：`ci.yml` run 48489453526（`9742d80`，五提交批次）六 job 全绿；本批无迁移路径改动，`Migrations` 按路径过滤未触发（符合设计）。docs-only tick `9f8072f` 复跑 run 48489980593 六 job 全绿。

## 附：N-8 审计同事务（独立立项，非迁移门禁）

- [x] **N8-1（P2）审计与用户变更同事务（fail-closed）**：按 [ADR 0003](../adr/0003-n8-audit-same-tx.md) 实施——新增 `repo.UserAuditTxRunner`（`repo.Storage` 契约变更，ADR 已定，属独立立项而非迁移范围）、`UpdateRole`/`UpdateStatus` 返回事务内 `UserChange{Before, After}`（锁序：批次锁 → 目标行 FOR UPDATE）、service 删事务外预读并收编 `recordAudit` 进闭包、`invalid_actor` 开事务前拒绝、审计失败回滚并返回 500、指标/日志/Redis 吊销移出闭包、双引擎 conformance 负向用例（外键违例强制审计失败）与交叉管理并发冒烟。验收口径：ADR 决策 6；完成后 CODE_REVIEW N-8 转「已修复」，metrics/admin 示例文档按 ADR 决策 7 同步。（ADR 已推送 `31d2e17`，`ci.yml` run 48490979372 六 job 全绿；docs-only，`Migrations` 按路径过滤未触发。）
  - 落地（2026-12-11）：实现栈 `31ac22d`（本体）→ 审查修正 `a0c6e89`（`writeAudit` 双 `%w` 保底层错误链，审计 INSERT 自身的 1213 可被方言重试识别）、`eaba0e5`（invalid_actor 不吊销、404 不记审计指标断言）、`8f0dc64`（`UserAuditTxCrossAdminConcurrent` 交叉管理并发冒烟：5 轮互降恰 1 成功 + 1 `ErrLastAdmin`、审计行数==成功数）→ `23d2434`（ADR 决策 2 措辞「可重入加锁」）→ `3d7b542`（vuln 门禁修复：x/net v0.64.0 + toolchain go1.26.12，属当日新 CVE 批，与 N8-1 无关）。CI run `48722155966` 5/6 绿（仅浮动 vuln 门禁红），run `48723270790`（head `3d7b542`）六 job 全绿。本机 PG16 全量 conformance 34/34（含并发冒烟与负向用例的 PG 半边；MySQL 半边由 CI integration job 执行）。CODE_REVIEW N-8 → 已修复；ADR 0003 待验证四项已全部确认。

## 门禁与 CI 映射

| 门禁 | 触发阶段 | 判定 |
|------|----------|------|
| G1 | Phase 1 | PG/MySQL legacy conformance（Users/OAuth/Audit/Todos）全绿；e2e 至少触发一次真实审计写入 |
| G2 | Phase 2 | PG conformance `legacy`+`bun` 全绿；PG app/e2e 全绿；单池启动/Close/timeout 断言通过；e2e 不再依赖 `repo/pg`（已通过 2026-12-09；`legacy` 子测试随 T2-6 删除） |
| G3 | Phase 2 | sqlc 零消费者后删除；conformance harness 已迁到存活包；sqlc drift 步骤移除，其余 CI job 全绿（已通过 2026-12-09） |
| G4 | Phase 3 | MySQL conformance `legacy`+`bun` 全绿；MySQL app/e2e 全绿；语句超时有结论（已通过 2026-12-10：conformance 双跑全绿；`E2E (MySQL)` run 48475866697；语句超时 run 48479010452） |
| G5 | 全程 | dbparity 结构/行为、迁移升级回放、现有 5 个 CI job（T3-5 新增 MySQL e2e job 后为 6 个）保持绿；integration/lint 双 tag 模式不退化 |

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

## 并行与合并建议

- T1-1 与 T1-2 可并行，但 T1-0 必须先做，否则 Audit 迁移没有可回归的 HTTP 路径。
- T2-0 先于 T2-1/T2-2：先借 Users/OAuth conformance 验证 dialect 接缝与统一写入，再让 Audit/Todos 复用同一路径。
- T2-1 与 T2-2 互不依赖，可并行；两者完成后再做 T2-4 的 legacy 字段删除。
- T2-3 与 T2-4 建议同一 PR：先加 PG `bun` subtest，再切单池，避免「两个池都活着但 legacy 空转」的中间态。
- T3-1 的 spike 结论先于 T3-2 代码；T3-5 必须等 T3-2/T3-4 稳定后再进 CI。

## 开放决策

1. **D1 MySQL bunstore 是否强制**：ADR 0002 已收口为强制（带止损）；判据见 T0-2 与 ADR 决策 2。
2. **D2 MySQL app/e2e 是否为正式支持门槛**：ADR 0002 已收口为是（G4）；ADR 0001 已把它列为「另立 gate」，本清单落为 T3-5。
3. **D3 `impl` label 去留**：单池后 `impl` 只剩一个值；保留便于看板连续性，移除减少噪声，二选一在 T2-5 记录。
4. **D4 MySQL 语句超时能力边界**：`max_execution_time` 只覆盖只读 SELECT；锁定读（`FOR UPDATE`）与锁等待另受 `innodb_lock_wait_timeout` 约束，ctx 取消后的服务端锁释放时点按 T3-6 评估实测；是否接受「DML 靠请求级 timeout」需在 T3-6 写清。
5. **D5 删除 mysql 手写实现的时点**：必须在 T3-3/T3-5 绿后；迁移/parity 测试是引擎 oracle，不随实现删除。
6. **D6 bunstore 包结构**：ADR 0002 已收口为单包 + dialect 策略；方言分支上限与止损见 ADR 决策 2。

## 估算与停止规则

- 量级：Phase 0 约 0.5–1 天；Phase 1 约 1.5–2 天（Audit 从零 + 夹具重构）；Phase 2 约 3–4 天；Phase 3 约 5–7 天；Phase 4 约 3–5 天。合计约 3 周量级，不是承诺。
- 停止规则：任一硬门禁红即停止扩展，记录失败项与数字；不把未覆盖项当成 0；不为了变绿跳过数据或用固定 sleep 掩盖竞态。

## 不在本审计范围

- `repo.Storage` 契约与 service/handler 行为改动；KV/Redis 与 MongoDB；迁移工具从 golang-migrate 切走；P2 治理项（仅列 T4-3，不与迁移混做）。
