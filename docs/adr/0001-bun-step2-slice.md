# ADR 0001: Step 2 bun 纵切边界

- 状态：Accepted（2026-12-03）
- 日期：2026-12-03
- 相关：[多数据库支持方案](../archive/db-strategy-proposal.md)、[数据库能力层选型短评](../archive/db-layer-selection-brief.md)

## 背景

Step 1 已把驱动选择收口到 `internal/repo/factory`，`repo.Storage` 与 service/http 未变。Step 2 原计划只切 `users` 基础 CRUD，但以下事实使「只切几个查询方法」不成立：

- `WithUserOAuthTx` 的回调同时返回 `UserRepo` 和 `OAuthRepo`（[tx.go](../../backend/internal/repo/tx.go)），auth 建号路径在单事务内写 users 与 user_oauth（[login.go](../../backend/internal/service/auth/login.go)）。
- 现有 PG 事务是 `pgx.Tx`，MySQL 事务是 `*sql.Tx`，bun 走自己的 `database/sql` 事务包装；把 bun 语句塞进旧事务没有现成接口（[选型短评](../archive/db-layer-selection-brief.md)已记录 sqlc `pgx/v5` 生成物与 bun 不能共用事务）。组合 Storage 可以让 `WithUserOAuthTx` 完全委托 legacy，但这样事务路径仍是 legacy、同一模块两套实现并存，Step 2 的核心风险没有被验证。
- 若 users 切 bun、OAuth 留 legacy，同一模块会并存两套实现，且事务路径无法双跑，错误归一和返回值也可能分叉。

## 决策

1. **切片单位**：Step 2 = `repo.UserRepo` 全量 + `repo.OAuthRepo` + `WithUserOAuthTx`，包含 `UpdateRole`/`UpdateStatus` 的 LastAdmin 守卫；OAuth 不留在 legacy。原「oauth 单独一步」合并进 Step 2。
2. **过渡期 Storage 组合**：bun 实现 Users/OAuth/WithUserOAuthTx；Todos/Audit 暂由 legacy 实现委托。工厂返回组合 Storage，`Ping`/`Close` 覆盖实际持有的句柄（PG 过渡期为 `pgxpool` + `database/sql` 两个）。MySQL 若复用同一个 `*sql.DB`，由 legacy 持有并只关闭一次，bun 以借用方式包装；不新增运行时 `REPO_IMPL` 开关。
3. **双跑验证**：集成测试抽共享 conformance 套件，在同一数据库容器内构造 legacy 与 bun 两套 `repo.Storage`，同一组断言按 subtest 跑两遍；这是 conformance，不是逐字段 diff，ID/时间戳不参与对比。`REPO_IMPL` 如保留，只允许存在于 integration test harness，不进入 factory/config/生产路径。
4. **Gate**：
   - PG/MySQL 双引擎行为套件全绿；`WithUserOAuthTx` commit/rollback；LastAdmin 并发；app 启动/ready/shutdown 与 e2e。
   - 探针：`List` 覆盖模糊搜索/深分页；新增 test-only upsert 探针（PG `ON CONFLICT`、MySQL `ON DUPLICATE KEY`），不改变 `repo.UserRepo` 契约。
   - raw-SQL 逃逸沿用提案硬门槛：生产 users/OAuth 查询 0 逃逸；test-only upsert 探针、`List` 的 ILIKE/LIKE 分支、LastAdmin 守卫等方言 SQL 按行记台账（[raw SQL 台账](../db-raw-sql-ledger.md)），不静默计入 0。
   - 错误归一：no rows → `ErrNotFound`；23505/1062 → `ErrAlreadyExists`；`ErrLastAdmin` 由守卫逻辑产生，不是数据库错误码。
   - `internal/dbparity` 继续作为引擎级 oracle：它直接对数据库执行 SQL，不接 `Storage`；bun 实现由 conformance 覆盖。
   - `DB_STATEMENT_TIMEOUT` 与池指标不变量；具体数字门槛沿用提案，不在本 ADR 写死。
   - SQLite/第三方方言成本不在本步范围，沿用提案后续门槛，Step 2 的 GO 结论不据此判定。
5. **时间盒**：5 个工作日（Phase B 的 3 天 + conformance 抽离与事务验证）。到期 Gate 未全绿就停止扩展，记录失败项和数字，回到 A/B 决策；不把未覆盖项当成 0。

## 后果

- Step 2 比原 Phase B 的「基础 CRUD + 探针」大，oauth 不再单独成步，后续顺序为 audit → todos；Step 2 后的审计与待办见 [多数据库迁移记录](../archive/db-migration-todos.md)。
- PG 过渡期连接预算不隐式翻倍：bun 主池 + legacy 小池（仅 Todos/Audit）的份额显式切分，总和不超原 `DB_MAX_CONNS`。legacy 份额取 `min(⌊DB_MAX_CONNS/4⌋, 4)` 且至少 1（4 作为 Todos/Audit 的固定上限），其余给 bun 主池；实际值在启动日志/指标中暴露。`DB_MAX_CONNS < 2` 时两个池无法各得至少 1，PG 启动直接失败。
- 两个池的 Prometheus collector 使用不同 namespace 或 `impl=legacy|bun` label，避免同名指标重复或不可区分；`Ping`/关闭路径同时覆盖实际句柄。
- 现有 `pg`/`mysql` 包测试保留到对应模块删除；共享 conformance 需要从驱动特有断言中抽离。
- 本 ADR 的「PG/MySQL 双引擎行为套件全绿」指 MySQL 的 `legacy` conformance 与 PG 的 `legacy` + `bun` 双跑均通过，**不表示 MySQL 已有 bun 实现**。
- **MySQL bunstore 不在本步**：MySQL 只保留 legacy 实现与 test-only upsert 探针，`conformance` 的 `bun` subtest 只在 PG 存在。MySQL bun 实现（`RETURNING`/`ILIKE`/`CURRENT_TIMESTAMP(6)`、UUID 默认值、1062 归一）及其 conformance 双跑另列后续步骤。
- **MySQL app/e2e 不在本步**：现有 app 启动/ready/shutdown 与 e2e 只覆盖 PG 路径，MySQL 由 repo/factory 集成测试覆盖。若后续要求 app 级双引擎验证，应作为独立 gate 加入，不能据此反推 Step 2 未完成。
- sqlc 继续只服务 legacy，删除仍在最后一步。

## 备选与否决理由

- **OAuth 留在 legacy**：技术可行——组合 Storage 可以让 `WithUserOAuthTx` 完全委托 legacy；否决理由是事务路径仍由 legacy 执行、同一模块双实现并存，Step 2 的核心风险（bun 事务）没有被验证，而不是做不到。
- **窄 UserRepo 接口**：否。`repo.Storage` 契约已冻结，service 不改；半实现会让同一请求在事务内外看到不同实现。
- **仅 TestMain 加 `REPO_IMPL` 跑两遍**：不采用。现有 PG/MySQL 测试直连各自句柄且有驱动特有断言，env 只能换构造器，无法复用同一套测试。

## 待验证

- bun 版本与 dialect；PG 用 `pgx/v5/stdlib` 的 `database/sql` 路径，确认 `bun.Tx` 满足 repo 所需执行接口。
- `DB_STATEMENT_TIMEOUT` 在 database/sql 路径生效；池指标从 pgxpool collector 覆盖到 sql.DB collector，并核对双池预算。
- LastAdmin：MySQL 保持 `READ COMMITTED` + 现有锁/重试语义；PG 默认是 `READ COMMITTED`，bun 路径仍显式设置，验证并发的锁行为与 legacy 一致。
- upsert 探针在 PG/MySQL 方言下的行为与错误归一；23505/1062 到 `ErrAlreadyExists` 的映射不变。

本 ADR 自 2026-12-03 起生效，Step 2 按此边界实施。
