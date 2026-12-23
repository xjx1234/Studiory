# 新增一种 SQL 方言（runbook）

面向把 `DB_DRIVER=postgres|mysql` 扩展为第三种 SQL 引擎（下文记为 `<x>`）的落地清单。
**「正式支持」的验收口径**与 MySQL 的 G4 相同：共享 conformance 全绿 + app 启动链与 HTTP e2e
在 CI 双跑 + 语句超时有结论。未走完前，文档只能写「实验/未验证」。

**边界**：`repo.Storage` 契约与 service/OpenAPI 不变——新增方言只替换装配与方言文件，
不得为方言改接口或业务层（ADR 0002）；业务侧永远看不到驱动名。

参考实现：MySQL 的完整落地过程（T3-1…T3-7，含方言 spike、并发与 JSON 语义差异的实测结论、超时边界）
记录在[迁移记录（已归档）](archive/db-migration-todos.md)；架构约束见 [ADR 0002](adr/0002-bun-step3-4-boundaries.md)。

## 1. 运行时

- **驱动**：选成熟的 `database/sql` 驱动（bun 方言的前提）。DSN 归一化放 `internal/config`
  （参考 `NormalizeMySQLDSN`：parseTime/时区/多语句开关），会话级前置条件在 `factory.Open`
  启动时校验并 fail-fast（参考 `verifyMySQLSessionMode` 的 `@@sql_mode` 检查——坏配置导致的
  静默数据损坏必须变成启动失败）。
- **方言策略**：新增 `internal/repo/bunstore/dialect_<x>.go` 实现 `Dialect` 接口——唯一约束错误
  映射、事务隔离与死锁重试策略、`updated_at` 表达式、`LIKE` 大小写语义与**通配符转义子句**
  （`seekCreatedAtID` 需支持 `(created_at, id)` 严格降序续页及微秒时间；`likeOp` + `likeEscapeClause`：反斜杠字面量在 PG/MySQL 写法不同，必须由方言给出，
  否则用户输入的 `%`/`_` 会变成通配）。共享文件**不得**按
  驱动分支（ADR 0002 决策 2）；先在方言 spike 中实测这些语义（错误码、行数语义、JSON 绑定/转义、
  collation），再写实现。
- **装配**：`factory.Open` 增加分支；`bunstore.New` 拥有并关闭句柄（测试用 `NewBorrowed`），保持单池。
- **语句超时**：把 `DB_STATEMENT_TIMEOUT` 映射到该引擎的服务端机制，并写明行为边界（哪些语句受控、
  取消后是否可能已提交），配可复现的 CI 断言；边界语义同步进 README 能力矩阵的限制项。

## 2. 迁移与声明

- `backend/migrations/<x>/`：golang-migrate 目录；首版可为当前结构快照的压缩起点。发布后受基线
  tag 不可变闸门约束（`scripts/check_migrations_immutable.sh`），修正历史请新增版本号。
- `backend/schema/<x>.sql`：声明「迁移链在 HEAD 的期望结构」；`scripts/atlas-drift.sh` /
  `scripts/atlas-gen.sh` 增加 case；`migrations.yml` 的 drift job 增加对应 service。
- 数据清洗/预检类手写迁移按 [backend/schema/README.md](../backend/schema/README.md) 的口径登记，
  不参与生成；含结构变更的手写迁移必须同步声明。

## 3. 门禁与测试

- **dbparity**：引擎 vs 引擎的结构/行为断言；information_schema 查询口径按方言适配，
  差异项须有 allowlist 与注释（参考 PG 表达式索引的 allowlist 先于分类拒绝）。
- **conformance harness**：`internal/repo/conformance/<x>harness`（TestMain + 容器 + 共享套件
  三个入口 `RunUsers`/`RunTodos`/`RunAudit`）。每个入口只校验自己需要的夹具——缺夹具必须在
  入口失败，不能静默跳过用例。
- **CI**：integration job（conformance + 迁移回放）与 e2e job（`E2E_DB_DRIVER=<x>`）各加一路。
  注意 `E2E_DB_DRIVER` 的枚举散在两处，必须同步扩展：`factory.Driver*` 常量与
  `e2e/main_test.go` 的 `switch`——缺一项新驱动会被直接判 unsupported 退出。
  工具版本单一来源沿用 `.github/workflows/migrations.yml` 的 `ATLAS_VERSION`，本地脚本会比对
  并警告版本不一致。
- **引擎细节断言**：迁移 golden 回放、upsert 探针、时间戳精度、CHECK 约束错误码、标识符大小写
  等引擎细节进 `<x>harness`，不要留在业务包内。

## 4. 文档收口

- README 能力矩阵与限制项；`docs/env-vars.md`（DSN、超时映射与边界）；`docs/db-raw-sql-ledger.md`
  方言表与差异动作；`docs/deploy.md`（DSN、账号权限、迁移 CLI、dirty 处置）；在 `docs/` 新建方言
  记录（参照[迁移记录](archive/db-migration-todos.md)的格式）登记阶段、验收记录与 CI 证据。

## 成本提示

每新增一种方言都会带来长期的对称成本：CI 双份容器与 job、harness/回放/引擎细节断言、声明文件与
超时边界维护。能力矩阵「明确不支持」一栏的存在意义就是：没有明确的产品收益时，不要为了「接口能扩」
而提前实现未验证的方言。
