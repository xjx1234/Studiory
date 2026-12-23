# ADR 0002: Step 3/4 边界（PG 单实现删 sqlc、MySQL bunstore 与支持门槛）

- 状态：Accepted（2026-12-08）
- 日期：2026-12-08
- 修订：2026-12-09 按 T2-4 实施明确决策 5 的借用方 Close 语义——`NewBorrowed` 不关闭任何句柄，共享连接由 harness/持有方关闭一次。
- 修订：2026-12-09 按 T2-5 实施记录决策 5 的 `impl` label 去留——保留该 label，单池后取值不变（PG=`bun`、MySQL=`legacy`），看板按此聚合；`store.NewPostgres` 与 `metrics/pgx_collector.go` 已删除。
- 修订：2026-12-09 按 T2-8 重估 N-8（变更 + 审计同事务）：单池后 bunstore 侧机制成本低（事务内 `Store` 可按 tx 构造任意 repo，`UpdateRole` 已复用外层事务），但落地需（a）新增事务运行器接口——属 `repo.Storage` 契约级变更，须先另立 ADR；（b）为手写 MySQL 写第二份实现（T3-4 即删除）；（c）把审计失败从「记录并继续」改为 fail-closed 的行为决策。决定：不在迁移内实施，T3-4 后以单一 bun 实现立项落地；过渡期如需收紧，先加 `admin_audit_write_failed_total` 指标 + 告警（无契约变更）。
- 修订：2026-12-10 按 T3-4 实施：工厂 MySQL 分支改为 `store.NewMySQL` → `bun.NewDB` → `bunstore.New`（生产由 `New` 拥有句柄，`NewBorrowed` 仅测试）；`impl` label 取值随生产实现统一为 `bun`；手写 mysql 实现退出生产装配，文件与驱动特化测试保留为引擎 oracle（D5：删除须在 T3-3/T3-5 绿后，归 T3-7）。
- 修订：2026-12-10 按 T3-5 实施：e2e 经 `E2E_DB_DRIVER` 参数化（默认 postgres；MySQL 复用 `StartMySQL` 已归一的 DSN），审计直查断言按驱动选择占位符与列文本转换；app 启动链与 HTTP e2e 在 MySQL+Redis 上新增独立 CI job（G4 的 app/e2e 半边；「正式支持」仍待 T3-6 语句超时结论）。
- 修订：2026-12-10 按 T3-6 实施：`DB_STATEMENT_TIMEOUT` 在 MySQL 下经 DSN 参数映射为会话 `max_execution_time`（毫秒，只读 SELECT；实测锁定读的锁等待同样受约束，3024）与 `innodb_lock_wait_timeout`（向上取整到秒、最少 1s，DML 锁等待兜底 1205）；`0` 维持不设置。请求级 ctx 取消不中止服务端执行（阻塞语句持续到锁等待结束，最坏为该预算；期间锁若释放，已取消请求的 DML 仍会提交），边界写入 [env-vars](../env-vars.md)；D4 结论见「待验证」T3-6 段。
- 修订：2026-12-10 按 T3-7 实施：删除手写 mysql 实现（`internal/repo/mysql`）及驱动特化测试——D5 关闭（T3-3/T3-5 已绿）；conformance harness 只跑 bun 单实现（`legacy` 子测试移除）；迁移升级回放、bun upsert 探针迁入 `conformance/mysqlharness`，conformance 与 dbparity 明确不覆盖的 3 个引擎细节断言（UTC 时间戳、CHECK 约束、身份大小写）一并迁入，避免删除时覆盖静默丢失。「正式支持」表述收口仍归 T4-2。
- 修订：2026-12-10 按 N-8 立项：同事务接缝（`UserAuditTxRunner`）、fail-closed 行为与事务内 before/after 的决策见 [ADR 0003](0003-n8-audit-same-tx.md)——本 ADR 决策 9「若需改 `repo.Storage` 契约，另立 ADR」与 N-8 重估修订的「先另立 ADR」均已兑现；实施任务见[待办](../archive/db-migration-todos.md) N8-1。
- 相关：[ADR 0001](0001-bun-step2-slice.md)、[多数据库迁移记录](../archive/db-migration-todos.md)、[多数据库支持方案](../archive/db-strategy-proposal.md)、[raw SQL 台账](../db-raw-sql-ledger.md)

## 背景

Step 2 已按 ADR 0001 完成：bun 承载 users/OAuth/tx，Todos/Audit 暂由 legacy 委托；PG 过渡期双池；sqlc 只被 `repo/pg` 消费；共享 conformance 只覆盖 Users/OAuth（PG 跑 `legacy`+`bun`，MySQL 只跑 `legacy`）。

Step 2 后的审计（[迁移记录](../archive/db-migration-todos.md)）确认三件事：

- 删除 sqlc 只被 PG 的 Todos/Audit 阻塞；MySQL 手写实现不依赖 sqlc，不必等 MySQL bunstore。
- Audit 的 repo SQL 目前零执行测试；e2e 的 admin 流程不触发 role/status 变更，审计写入没有真实执行路径。
- MySQL 无 bun 实现、无 app/e2e，未进 CI 支持矩阵；现有文档没有 MySQL 支持表述。

本 ADR 锁定 Step 3（PG 单实现 + 删 sqlc）与 Step 4（MySQL bunstore + MySQL app/e2e）的边界、门禁、时间盒与非目标；任务粒度与验收细节以[迁移记录](../archive/db-migration-todos.md)为准。

## 决策

1. **阶段与顺序（锁定）**
   - Step 3（PG）：扩 conformance（legacy 双引擎基线，含 Audit/Todos）→ 引入 dialect 接缝并统一 users/OAuth 写入（T2-0）→ bun Audit → bun Todos → harness 外迁 + PG `bun` subtest + 单池 + app/e2e（同一 PR）→ 测试/文档/清 pgxpool 遗留 → 删 sqlc 与 `repo/pg`。门禁按 G1→G3。
   - Step 4（MySQL）：1 天方言 spike（硬门禁）→ 方言分支 → MySQL conformance `bun` subtest → 工厂切 bunstore → MySQL app/e2e + 语句超时结论 → 清理手写实现。门禁按 G4。
   - Atlas/迁移标准化是 Phase D 独立立项，不插入 Step 3/4。

2. **bunstore 包结构：单包 + dialect 策略，不拆双包**
   - 保留单个 `internal/repo/bunstore`：Store/事务外壳/`Ping`/`Close`/查询构造骨架共享；方言职责全部收进 `dialect.go` 窄接口与 `dialect_pg.go`/`dialect_mysql.go`，至少覆盖：错误映射（23505/1062 等）、事务重试与隔离级别（1213 重试、`LevelReadCommitted`）、时间戳表达式（`CURRENT_TIMESTAMP` vs `CURRENT_TIMESTAMP(6)`）、插入/更新策略、关键字/大小写算子（`ILIKE` vs `LIKE`）。共享层只调用策略，不做引擎判断；策略由工厂在装配时选择，不做运行时 `REPO_IMPL` 或环境变量开关。
   - 共享 repo 文件（user/oauth/todo/audit/store）不得出现 driver 条件分支；方言相关 SQL 片段与行为按行登记 [raw SQL 台账](../db-raw-sql-ledger.md)。
   - 若方言差异突破该边界（共享文件被迫加分支，或 LastAdmin/upsert 收敛不到可审计的少数片段），触发 T0-2 止损：保留手写 MySQL，删除 MySQL bun 代码与 `NewBorrowed`，不为「单实现」付长期双分支成本。

3. **统一写入路径：客户端 id + 显式列 + Exec 后回查，不使用 RETURNING**
   - `users`/`user_oauth`/`todos`/`admin_audit_logs` 的主键由 Go 侧生成 UUID 并显式写入（MySQL 主键无库默认；PG 列默认保留但 repo 不再依赖）；`created_at`/`updated_at` 不在 INSERT 中写，交给库默认；禁止写零值 UUID 或零值时间。
   - 写入类别与判定口径（实现与 conformance 按此执行）：
     - INSERT：显式列 + 客户端 id；插入后按 id 回查，不使用 `RETURNING`。
     - 普通 UPDATE：Exec 后按 id 回查；仍写 `updated_at`（表达式由 dialect 提供，与 INSERT 的「不写」规则不同）；`RowsAffected == 0` 不判 `ErrNotFound`，值未变化的 no-op 更新必须返回行，not found 由回查决定。
     - CAS（`UpdatePasswordIfUnchanged`）：继续用 `RowsAffected` 判是否命中，并写 `updated_at`。
     - DELETE：用 `RowsAffected` 判 not found（DELETE 没有 no-op 语义）。
   - 理由：MySQL 无 `RETURNING`；统一路径消除共享代码里的结构性分支，代价是 PG 每次写入多一次回查。该代价仅报告，不作门禁。

4. **conformance harness 存活位置**
   - 新建 integration 专属包 `internal/repo/conformance/pgharness` 与 `internal/repo/conformance/mysqlharness`，作为 TestMain/容器/迁移/`testDB`/锁等待夹具的最终位置；`conformance` 套件保持引擎无关。
   - harness 复用 `internal/testutil/integration` 的 `StartPostgres`/`StartMySQL`（已含容器与迁移），不再各自复制容器参数；每个引擎一个包，保持 CI 可分步运行与按步注解。harness 必须调用返回值的 `Close`（`StartPostgres` 会创建 pgxpool；Step 3 后若该池无人使用，再评估只返回 DSN 的 testutil 变体）。
   - 过渡期 PG harness 在同一父测试下保留 `legacy`+`bun` subtest，删 `repo/pg` 时 `legacy` 消失；MySQL 同理：Step 4 加 `bun`，删手写实现后 `legacy` 消失。MySQL 迁移回放与 upsert 探针随实现包删除迁入 `mysqlharness`；dbparity 保持在原处。
   - CI 集成测试步骤改为指向 harness 包；删除实现包不得顺带删除共享套件。

5. **PG 单池与所有权**
   - 工厂只保留 `store.NewPostgresSQL` → `bun.NewDB` → `bunstore.New`（拥有并关闭句柄）；删除 `splitPGPool`、`DB.PGPool`、`App.PGPool`、双池预算/启动日志与 `DB_MAX_CONNS >= 2` 约束；保留 `MinConns <= MaxConns` 钳制。
   - `DB_STATEMENT_TIMEOUT` 必须在 SQLDB 上仍生效；池指标只保留 `database_sql_*`（`impl` label 去留在实施时记录）；pgxpool collector 与 `store.NewPostgres` 在无调用方后删除。
   - `New` 拥有句柄；`NewBorrowed` 仅用于 legacy 并存的测试双跑：借用方 `Close` 不关闭任何句柄，共享连接由 harness/持有方自行关闭且只关一次；不进入生产工厂；无论 Step 4 结果如何，最后删除。
   - 本 ADR 取代 ADR 0001 决策 2 中「MySQL 生产期以借用方式包装」的安排：生产工厂一律由 `New` 拥有句柄，借用只存在于测试双跑。
   - e2e 改用 `app.App.Store`（`repo.Storage`）与 `a.SQLDB`，不再 import `repo/pg`。

6. **MySQL 支持表述与门槛**
   - 正式支持 = G4 全绿：MySQL conformance `legacy`+`bun`、MySQL app/e2e（启动/ready/shutdown + 现有 HTTP e2e）进 CI、语句超时有结论。
   - 该门槛前，README/能力矩阵只能写「测试目标」，不得出现「正式支持」表述（如实描述现有 `mysql/` 实现或测试目标不算）；若 T3-5 延期，Step 4 结论记为「MySQL 仍为测试目标」。

7. **门禁**
   - G1（Phase 1）：PG/MySQL legacy conformance（Users/OAuth/Audit/Todos）全绿；e2e 至少触发一次真实审计写入。
   - G2（Step 3 中段）：PG conformance `legacy`+`bun` 全绿；PG app/e2e 全绿；单池启动/Close/timeout 断言通过；e2e 不再依赖 `repo/pg`。
   - G3（Step 3 完成）：sqlc 零消费者后删除；harness 已迁到存活包；sqlc drift 步骤移除；其余 CI job 全绿。
   - G4（Step 4 完成）：MySQL conformance `legacy`+`bun` 全绿；MySQL app/e2e 全绿（新增 CI job 或参数化 driver）；语句超时有结论。
   - G5（全程）：dbparity 结构/行为、迁移升级回放、现有 CI job 保持绿（T3-5 新增 job 同样纳入）；integration/lint 双 tag 模式不退化。

8. **时间盒**
   - Step 3：5–6 个工作日（Phase 1 约 1.5–2 天 + Phase 2 约 3–4 天）；Step 4：5–7 个工作日，其中方言 spike 1 天。
   - 到期未达门禁：停止扩展，记录失败项与数字，按止损/回退决策处理；不静默延期，不把未覆盖项当成 0。

9. **非目标与冻结项**
   - `repo.Storage` 契约与 service/handler 行为不变；不新增运行时实现开关。
   - KV/Redis、MongoDB、SQLite/第三方方言承诺、Atlas 迁移标准化不在本 ADR。
   - 「用户变更 + 审计同事务」（N-8）不在迁移中夹带；若需改 `repo.Storage` 契约，另立 ADR。

## 与待办清单开放决策的对应

- D1（MySQL bunstore 是否强制）：本 ADR 强制，止损判据见决策 2、8。
- D2（MySQL app/e2e 是否正式支持门槛）：本 ADR 是，见决策 6、G4。
- D3（`impl` label 去留）：实施 T2-5 时记录，不在本 ADR 预设。
- D4（MySQL 语句超时边界）：`max_execution_time` 只覆盖只读 SELECT；`FOR UPDATE`、`innodb_lock_wait_timeout`（默认 50s）与 ctx 取消后的锁释放时点由 T3-6 评估给出结论，结论进 G4。
- D5（删除手写 MySQL 时点）：T3-3/T3-5 绿后；迁移/parity 测试是引擎 oracle，不随实现删除。
- D6（bunstore 包结构）：本 ADR 锁定单包 + dialect 策略，见决策 2。

## 后果

- 删 sqlc 后需同步：`repo/pg`、`sqlc/gen`、CI sqlc 安装/校验步骤、lint 排除、`docs/architecture.md`、`constraints_test` 中的路径示例、README/tech guide/examples；覆盖率按 CI 实测重估，不得静默降门槛。
- dbparity 仍是引擎级 oracle（结构/外键/迁移回放），conformance 是行为 oracle；两者互不替代。
- MySQL 若止损，生产仍是手写 MySQL，文档与 CI 矩阵按「测试目标」收口，不宣称单实现。
- PG 写入多一次回查；池指标从 pgxpool 切到 database/sql 的可观测差异按现有 collector 口径保留。
- MySQL 排序规则沿用 legacy ci 口径：`=`/`LIKE` accent-insensitive + PAD SPACE，比 PG `lower()` 更宽（重音变体撞唯一索引、尾随空格被忽略；`_bin` 列同样 PAD SPACE）。T3-2 保留该口径，差异登记于[台账](../db-raw-sql-ledger.md)；conformance 不覆盖，证据 `scripts/spike-mysql.sql`。
- bun MySQL `AppendString` 静默丢弃 `'\x00'`（PG 报错、legacy MySQL 参数化路径保留）；自由文本含 NUL 时行为不同，仅登记不校验。
- MySQL 事务重试口径统一收进 `runTx`：只重试 1213（死锁时整事务已被 InnoDB 回滚，重跑闭包安全），1205 不重试（默认等满 `innodb_lock_wait_timeout`，重试只会放大尾延迟）。T3-2 起 `WithUserOAuthTx` 也获得重试（legacy MySQL 该路径不重试，属接受的行为升级）；重试安全前提是回调无 DB 外副作用，唯一生产调用方 login.go 已核实为纯 DB 操作。

## 备选与否决理由

- **双包 `pgbunstore`/`mysqlbunstore`**：Store/事务/Close/测试装配重复，方言片段并不会更少；单包 + 策略文件更小，止损边界也更清晰。
- **PG 保留 RETURNING、MySQL 分支回查**：两种结构路径都要测试，共享代码出现 driver 分支，收益只是一次往返。
- **保留 sqlc 直到 MySQL 完成**：sqlc 只服务 PG Todos/Audit，MySQL 不消费；删 sqlc 不等 MySQL。
- **运行时 `REPO_IMPL` 切换**：违反既有约束；实现选择只发生在 factory 装配与测试。
- **harness 留在 pg/mysql 实现包**：删包会连共享套件与 bun 双跑一起删掉，已由审计确认。

## 待验证

- MySQL spike：**已完成（T3-1，2026-12-10）**——客户端 UUID 写入/回查、零值 id（DB 静默接受，不变量在 `uuid.New()` 构造侧）、UPDATE no-op（changed-rows 语义，必须 Exec 后回查）、`CURRENT_TIMESTAMP(6)`、JSON 类型/读回与转义、`LIKE` 大小写（ci/`_bin` 分流）、1062（`*mysql.MySQLError` 保留）、`LevelReadCommitted` 生效（`innodb_trx` 探针；`@@transaction_isolation` 不可作探针）、`FOR UPDATE` 阻塞与锁序反转 1213（重试闭包成功）、借用连接 Close（`bun.DB.Close` 关闭共享池）。当时未覆盖的 `max_execution_time`/`innodb_lock_wait_timeout`/ctx 取消锁释放已由 T3-6 补齐（见下一条）。证据见 [todos](../archive/db-migration-todos.md) T3-1 落地段。
- MySQL 语句超时（T3-6，2026-12-10）：实测 8.4.13——`max_execution_time` 中断扫描型只读 SELECT 报 3024（连接可复用）；**`SELECT ... FOR UPDATE` 的锁等待同样受其约束**（推翻「锁定读不受约束」的预期），DML 不受约束（慢 UPDATE 正常完成，被锁 UPDATE 走 1205）。锁等待兜底为 `innodb_lock_wait_timeout`（默认 50s，本步起与 `max_execution_time` 同预算下发）。ctx 取消只关闭客户端连接：服务端阻塞语句持续到锁等待结束（6s 预算实测 ~6.1s 消失），期间锁被释放则已取消请求的 DML 照常提交（实测写入生效）。`SLEEP()`/`BENCHMARK()` 吸收中断不报 3024，集成断言用 cross join 扫描。证据见 [todos](../archive/db-migration-todos.md) T3-6 落地段。
- JSON `type:` tag：`bun:"type:jsonb"` 是编译期 struct tag，无法按方言切换；已验证该 tag 参与 DML 编码（T2-1，pinned bun 源码 + conformance 实测，见[台账](../db-raw-sql-ledger.md)）。**T3-1 结论：不需要方言模型接缝**（`type:jsonb` + `json.RawMessage` 两方言一致）；转义正确性依赖 `sql_mode` 无 `NO_BACKSLASH_ESCAPES`，T3-2 已实现 `factory.Open` MySQL 分支的 `verifyMySQLSessionMode`（DB 往返校验 `@@sql_mode`；`mysqlDialect()` 纯构造器不承担），不满足即 fail-fast；`nil` `json.RawMessage` 落 JSON null 而非 SQL NULL。
- PG 单池：`statement_timeout`、`MinConns <= MaxConns`、`database_sql_*` 指标。
- Audit JSON：nil map → JSON null（文本 `"null"`）与 SQL NULL 的区分；单键/逐 key 文本断言。
- harness 外迁：双 tag 构建/lint、CI 步骤路径、每引擎一个 TestMain。

本 ADR 自 2026-12-08 起生效，Step 3/4 按此边界实施。
