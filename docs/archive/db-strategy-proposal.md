# 多数据库支持方案（讨论稿，已归档）

> 状态：已归档（历史文档，2026-12-23）。讨论稿写于 2026-12-03，代码基线 `main @ a30382c`；
> 其中的方案已全部落地（bun 单实现、双引擎、Atlas 声明式 schema），不再更新。
> P1-1 决策已记录在 [CODE_REVIEW.md](CODE_REVIEW.md)：保留 MySQL，迁移采用压缩快照起点，bun 按「约束 → users 纵切 → 逐模块 → 删 sqlc」四步推进；
> 落地过程与证据见[迁移记录](db-migration-todos.md)。

## 1. 目标与约束

目标：为后端提供多数据库引擎能力（不止 MySQL），新增引擎的边际成本可度量；设计为后续引擎留余地，但不为假想需求预建抽象。

已定约束（不重开）：

- 脚手架只交付能力（连接/切换、统一口径、入口、文档），不改业务模块。
- 先共享地基，再限时 spike，带硬性数字门槛；每个方案下不变量必须保持。
- 不引 GORM；ent 只作为 bun 触雷后的有界对比，不并行投入。
- 测试账号最小权限；生产 MySQL DSN 必须字面量 `tls=true`。
- 没进 CI 测试矩阵的"支持"不对外承诺。

## 2. 现状（已验证事实）

- 双轨确认：`backend/sqlc.yaml` 仅 postgresql engine（4 个 query 文件 → `backend/internal/repo/sqlc/gen`，pgx/v5 类型）；PG repo 消费 sqlc；`backend/internal/repo/mysql/store.go` 为 34 个手写方法（另有 `audit_repo.go`）。
- 业务缝已存在：`backend/internal/repo/store.go` 的 `Storage` 接口（Users/OAuth/Todos/Audit/UserOAuthTxRunner/Ping/Close），service 不依赖驱动类型。
- 错误归一已有雏形：`backend/internal/repo/errors.go`（ErrNotFound/ErrAlreadyExists/ErrLastAdmin）；23505（PG）与 1062（MySQL）分别在各自实现里映射。
- 迁移：`backend/migrations`（PG）与 `backend/migrations/mysql`（MySQL，压缩快照起点模型），版本以目录内最大编号为准；运行时 golang-migrate v4.17.0 + 嵌入迁移。
- 等价性闸门已在 CI：`backend/internal/dbparity`（结构 parity）、`behavior_integration_test.go`（同场景 PG/MySQL 行为对比）、嵌入迁移的升级路径测试。这是换实现的 oracle，不重建。

## 3. 候选与取舍

### 3.1 运行时（SQL 访问层）

推荐 bun：README 已核实支持 PostgreSQL、MySQL/MariaDB、MSSQL、SQLite、Oracle，基于 `database/sql`，SQL-first、无代码生成。它替换的是 repo 实现层（`pg/*` + `mysql/store.go` → 单实现），不是 `repo.Storage`。

候选对比：

- sqlc 双引擎（Option A 回退）：保住编译期类型安全，但查询文件仍按方言各写一份（占位符/函数差异），"各写各的"只减不消。
- upper/db：唯一把 SQL 与 MongoDB 放进同一 DAL 的项目（README 已核实适配器列表），但自成一套 DAL（选它 = 换掉 bun+Atlas 全线）、生态与活跃度需评估、KV 不覆盖；当前不选。
- ent：schema-as-code + 自有迁移栈，过重；此前已否。
- GORM：隐式行为多、方言保证弱；排除。

### 3.2 迁移

- Atlas 做生成/校验，golang-migrate 继续做执行（Atlas 可产出 golang-migrate 格式，此前验证过一次，spike 内复验）。
- 存量迁移不可变；未来变更由声明式 schema 生成 PG/MySQL 双子迁移。
- SIGNAL 预检、临时存储过程等自定义 DDL 标注为 custom migration，不参与生成，但必须保留行为测试覆盖。

### 3.3 KV

- 支持范围 = Redis 协议（Redis/Valkey/KeyDB 换地址即可）。
- 统一扩展点 = 窄端口：`backend/internal/session`（含 MGet 语义）、auth cache 接口（Eval/SetNX）、go-limiter Store。这三个端口就是可替换缝。
- 不引 gokv：README 自述接口未定、v0.x 期内可含破坏性变更；核心接口 `Set/Get/Delete/Close` 表达不了我们依赖的 Lua 原子脚本、SetNX、TTL 计数。
- 嵌入式 KV（LevelDB 类）列为独立品类：仅单副本场景可承诺（限流/session 无法跨副本共享），需要时单独立项。

### 3.4 文档型

- MongoDB 不在计划内。需要时走官方 mongo-go-driver + 可选薄 ODM（mgm/qmgo），作为独立存储类别在 `repo.Storage` 以下实现，测试/运维/迁移另立矩阵。
- 成本量级：一次性 3–4 周起，且每个后续 repo 功能需双实现；建议限定在单模块仓储，而非整库切换。

## 4. 推荐方案（分阶段）

Phase A — 冻结 spike 合同（0.5 天）

- 本地分支 `spike/bun-atlas`；oracle = 现有双引擎集成测试 + dbparity；生产路径不动；gates 不过即回退。

Phase B — bun+Atlas 纵切片（3 天）

1. 工厂：`DB_DRIVER` → {bun dialect, sql driver, DSN}；PG 切 pgx stdlib（database/sql）。
2. users 切片：基础 CRUD（GetByID/Phone/Email、Create、CAS 改密）+ 三个探针查询（模糊搜索、upsert、深分页）。
3. 错误归一收敛到一处：no rows→ErrNotFound；23505/1062→ErrAlreadyExists；按需扩展 23503/1451 等。
4. Atlas 切片：仅 users 表生成 PG/MySQL 双版 diff；验证 expression index（`lower(email)`）与 MySQL canonical 列的可表达性。
5. 不变量验证：`DB_STATEMENT_TIMEOUT` 在 database/sql 下仍生效（pg_sleep 断言）；metrics 从 pgxpool collector 切到 sql.DB collector 后池指标仍可采。

Phase C — 全量 port（GO 后 1–1.5 周）

- 单实现替换两套；`repo.Storage` 与 service 零改动；含 OAuth/Todos/Audit/tx、UpdateRole/UpdateStatus 守卫（MySQL 派生表 workaround 计入逃逸台账）；删除 sqlc；CI 闸门原样回归。

Phase D — 迁移标准化（3–5 天）

- 声明式 schema 成为新增变更的单一来源；CI 加 atlas drift check；产出《新增一种方言》runbook 与三档能力矩阵（实测支持 / 协议兼容 / 明确不支持）。

## 5. 门槛与测量

硬门槛：

1. users 探针查询 raw-SQL 逃逸 = 0（upsert 的方言子句除外，按行记录台账）；
2. 第三方方言接入成本 = 改动文件数（spike 内加 SQLite dialect 实测，只测成本、不承诺可用性）；
3. 错误归一 LOC（目标 ≤ 单文件 ~50 行并含测试）；
4. 双引擎行为断言 + dbparity 全绿；
5. statement_timeout 与池指标两个不变量保持。

仅报告：bun 相对 pgxpool/sql.DB 的 p95。

GO/NO-GO：任一硬门槛不过 → 回退 Option A（sqlc 加 mysql engine + 统一错误层），结论记入 `CODE_REVIEW.md`。

## 6. 成本

- 一次性：B 3 天；C 7–10 天；D 3–5 天；合计约 2.5–3 周。
- 持续：bun 单实现替代双轨，repo 功能恢复单份实现；Mongo/KV 若立项另计。

## 7. 风险

- pgxpool → database/sql 的性能/观测回退。缓解：指标切 sql.DB collector；timeout 走连接参数；p95 报告。
- upsert 与 MySQL 派生表守卫的方言泄漏可能让逃逸 >0。缓解：台账按行记录、集中在单文件。
- Atlas 声明式与 SQL-first 双源漂移。缓解：存量不可变 + drift check + dbparity 双保险。
- custom migration（SIGNAL 预检）不可自动生成。缓解：文档标注 + 行为测试覆盖。
- gokv / upper/db 生态风险（已避开）。

## 8. 待外部评审的问题（请重点攻击）

1. database/sql 化是否可接受？pgxpool 的 statement timeout、池指标、性能在 bun 路径下有无我们没列出的隐性代价？
2. 逃逸门槛「0，upsert 方言子句除外」是否现实？应否改成「按方言集中 ≤N 行且可审计」？
3. Atlas 只做「生成 + drift 校验」、执行仍用 golang-migrate，是否过度保守？声明式 schema 何时该成为唯一事实源？
4. Option A 回退（sqlc 双引擎）是否只是把问题延后？GO/NO-GO 判据是否应更早量化？
5. upper/db 作为 SQL+Mongo 一体 DAL 被否，理由是否充分？什么条件下应翻案？
6. 第三方方言成本用 SQLite 测（轻）还是 MSSQL 测（贴近企业需求）更合理？
7. KV 窄端口 + 拒绝 gokv 的立场，是否会在某个真实场景下失效？

## 9. 证据来源（便于复核）

- bun README：https://github.com/uptrace/bun（方言列表、"built on database/sql"）
- gokv README：https://github.com/philippgille/gokv（`Store` 接口、"The interface is not final yet"、"API is not stable ... v0.x.y"）
- upper/db README：https://github.com/upper/db（适配器列表含 MongoDB）
- 本仓库：`backend/sqlc.yaml`、`backend/internal/repo/{store.go,errors.go,mysql/store.go,pg/}`、`backend/internal/dbparity`、`backend/internal/repo/mysql/migrations_integration_test.go`、`.github/workflows/{ci.yml,migrations.yml}`
