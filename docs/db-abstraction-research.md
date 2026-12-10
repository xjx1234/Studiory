# Go 数据访问层选型调研：配置化切换数据库

> 现状基线已过期（2026-12-10）：本文是 2026-12-01 的选型调研快照；其中的 `repo/mysql`、`repo/sqlc`、`sqlc.yaml` 等路径随后续迁移已删除，当前实现见 [bunstore](../backend/internal/repo/bunstore) 与 [ADR 0002](adr/0002-bun-step3-4-boundaries.md)。保留原文仅作决策历史，引用前先对照当前代码。
>
> 目标：使用者只改配置就能选 PostgreSQL / MySQL（理想再加 SQLite），**不需要为驱动差异写适配代码**；业务模块自己声明字段与查询条件。
>
> 调研与验证日期：2026-12-01。所有"支持/不支持"结论只以官方文档、官方仓库元数据、本仓库实际代码为依据；未取得可靠依据的项标注为"未证实"，不做推断。

## 1. 结论先行

**没有单一候选同时满足全部 8 条。** 差距不在"能不能接上驱动"，而在三处：方言相关 SQL（upsert / RETURNING）、统一错误码、已发布迁移的不可变性。

| 结论 | 内容 |
|---|---|
| 可直接采用 | **bun**（唯一同时做到"统一执行入口 + 运行时切 PG/MySQL/SQLite"的成熟 ORM）；**Atlas**（多方言版本化迁移 + `atlas.sum` 完整性校验）；**go-redis**（缓存，维持现状，不并入 SQL 抽象） |
| 需自建 | 统一错误码映射（所有候选都缺死锁/超时归一）、upsert/RETURNING 的方言收敛助手、多数据源按名注册 |
| 明确不采用 | sqlc、jet 作为"切换层"（本质是编译期按方言生成，属架构性不满足）；go-cloud（非 SQL 查询抽象且自述 alpha）；Dapr（KV 状态存储，官方明确不支持关系查询）；upper/db（缺 upsert/迁移/错误归一）；go-zero（可满足但需整体换框架）；脚手架模板（单库绑定，只借分层不借数据层） |
| 推荐组合 | **bun + Atlas + 保留现有 `repo.Storage` 接口 + 自建 `errorx` 映射 + 现有 go-redis**；若团队更看重 schema 即代码，备选 **ent + Atlas** |

## 2. 评估口径

"满足"的判定标准（避免把"能接驱动"当成"满足"）：

1. **统一执行入口**：存在一个接口同时覆盖 `Exec / Query / QueryRow / Begin`，且事务对象与连接对象**同类型或同接口**，业务代码不出现 `*sql.DB`、`pgx.Tx`、`sql.Tx`。
2. **驱动可插拔**：同一份已编译代码，靠配置在 PG / MySQL（/SQLite）之间切换，**不需要重新生成代码、不需要改业务 SQL**。
3. **方言适配**：占位符、标识符引用、upsert、RETURNING 四类差异由框架处理，或有官方认可的统一收敛点。
4. **错误归一**：唯一冲突、死锁、超时能拿到与驱动无关的错误值。
5. **迁移**：版本化 + 多方言 + 已发布迁移不可变（有工具级校验，而非口头约定）。
6. **多数据源**：多个库（或 SQL + 缓存）并存，可按名获取。
7. **成熟度**：维护活跃、许可清晰、有真实生产使用。
8. **兼容成本**：相对本仓库（sqlc 生成 + PG/MySQL 双实现）需要改动多少。

## 3. 总览矩阵

图例：✅ 满足 · ⚠️ 部分满足/需自行收敛 · ❌ 缺失或不适用

| 方案 | 1 统一入口 | 2 运行时切方言 | 3 方言适配 | 4 错误归一 | 5 迁移 | 6 多数据源 | 一句话判断 |
|---|---|---|---|---|---|---|---|
| **bun** | ✅ `bun.IDB` | ✅ PG/MySQL/SQLite/MSSQL/Oracle | ⚠️ 占位符/引用 ✅；upsert 需 feature 分支；RETURNING 仅 PG/SQLite | ❌ 无统一码 | ⚠️ 版本化 ✅、多方言需 Go 迁移、无 checksum | ⚠️ 多实例，无按名 | 最贴合目标，缺口需自建 |
| **ent** | ✅ `ent.Client`/`Tx`（builder 风格） | ✅ `ent.Open(dialect.X, dsn)` | ⚠️ upsert ✅；UPDATE/DELETE 无 RETURNING API | ⚠️ `IsNotFound`/`IsConstraintError`，无死锁/超时 | ✅ Atlas 版本化 + 多方言 + `atlas.sum` | ⚠️ 多 client | 能力最完整，改动最大 |
| **GORM** | ✅ `*gorm.DB` | ✅ PG/MySQL/SQLite/SQLServer | ⚠️ upsert ✅ 自动翻译；RETURNING 仅 PG/SQLite/SQLServer | ⚠️ `TranslateError` 只覆盖唯一/FK/CHECK | ❌ 内置仅 AutoMigrate（官方建议换 Atlas） | ⚠️ 多实例 | 生态最大，迁移与错误码偏弱 |
| **sqlc** | ⚠️ 生成 `Queries`+`WithTx`，但按 `sql_package` 分叉 | ❌ 编译期按 engine 生成 | ❌ SQL 即方言 | ❌ | ❌ 不管迁移 | ⚠️ 多 package | 与"配置切换"目标结构性冲突 |
| **jet** | ⚠️ 共享 builder 接口，类型来自方言包 | ❌ 类型不通用 | ⚠️ 生成期适配，不能跨库共用 | ❌ | ❌ | ⚠️ 多实例 | 类型安全好，不可切库 |
| **upper/db** | ✅ `db.Session` | ✅ PG/MySQL/SQLite/MSSQL/Mongo | ⚠️ 占位符/引用 ✅；upsert ❌；RETURNING ❌ | ⚠️ 仅 `ErrNoMoreRows` | ❌ | ⚠️ 多 Session | 抽象对，细节缺 |
| **go-cloud** | ❌ 只有连接 opener | ⚠️ 仅 PG/MySQL 连接串 | ❌ | ❌ | ❌ | ⚠️ URL mux | 不是数据访问层 |
| **Dapr** | ❌ | ❌ | ❌ | ❌ | ❌ | ✅ 按 component 名 | KV 语义，不适用 |
| **xorm**（补充） | ✅ `Engine`/`Session` | ✅ MySQL/PG/SQLite/MSSQL/Oracle | ⚠️ 占位符 ✅；upsert/RETURNING 无统一 API | ❌ | ⚠️ `Sync2` 自动同步，非版本化 | ⚠️ 多 Engine | 可切库，但缺的项和 GORM 一样多 |
| **go-zero**（补充） | ✅ `sqlx.SqlConn` | ⚠️ MySQL 一等，PG 有方言，SQLite 未见官方一等支持 | ⚠️ sqlbuilder 处理占位符/引用；upsert 无统一 | ❌ | ❌ 无内置版本化迁移 | ✅ 多 Conn + Redis 缓存一体 | 唯一 SQL+缓存一体，但要换框架 |
| **go-clean-arch** | ❌ 直接 `database/sql` | ❌ MySQL 单库 | ❌ | ❌ | ❌ | ❌ | 分层参考，非数据层方案 |
| **evrone/go-clean-template** | ❌ | ❌ PostgreSQL 单库 | ❌ | ❌ | ⚠️ 自动迁移（`-tags migrate`） | ❌ | 同上 |
| **wild-workouts** | ❌ | ❌ Firestore（NoSQL） | ❌ | ❌ | ❌ | ❌ | DDD 教学示例，不适用 |
| **Atlas**（迁移专用） | — | — | — | — | ✅ 版本化 + 多方言 + `atlas.sum` + lint | — | 只解决第 5 条 |
| **本仓库现状**（基线） | ⚠️ 两套入口（sqlcgen / executor） | ✅ `database.driver` 配置 | ❌ 手写两套 SQL | ⚠️ 仅 3 个错误 | ⚠️ PG 7 版 / MySQL 3 版，无 checksum | ⚠️ 单库 + 独立 Redis | 目标未达成 |

## 4. 分项明细

### 4.1 统一执行入口与事务

| 方案 | 连接对象 | 事务对象 | 是否同接口 | 业务能否不碰 `*sql.DB` |
|---|---|---|---|---|
| bun | `*bun.DB` | `bun.Tx` | ✅ 均实现 `bun.IDB` | ✅ 仓库持有 `bun.IDB`，`RunInTx(ctx, opts, fn(ctx, tx))` 内部换取 |
| ent | `*ent.Client` | `*ent.Tx` | ⚠️ API 相似但非同一 interface | ✅ |
| GORM | `*gorm.DB` | `*gorm.DB` | ✅ 同一类型 | ✅（但链式对象有状态，复用需谨慎） |
| upper/db | `db.Session` | `db.Tx` | ✅ 同接口 | ✅ |
| go-zero | `sqlx.SqlConn` | `sqlx.Session` | ✅ `TransactCtx(fn(ctx, session))` | ✅ |
| xorm | `*xorm.Engine` | `*xorm.Session` | ✅ | ✅ |
| sqlc | `*sqlcgen.Queries` | `Queries.WithTx(tx)` | ⚠️ `DBTX` 由 `sql_package` 决定（`pgx/v5` 与 `database/sql` 不通用） | ⚠️ |
| jet / go-cloud / Dapr | — | — | ❌ | — |

依据：bun 的 `IDB` 与 `RunInTx`（[pkg.go.dev/uptrace/bun](https://pkg.go.dev/github.com/uptrace/bun)）；go-zero `SqlConn`/`TransactCtx`（[pkg.go.dev/.../stores/sqlx](https://pkg.go.dev/github.com/zeromicro/go-zero/core/stores/sqlx)）；upper/db `Session` 与 `sess.SQL()`（[upper.io/v4](https://upper.io/v4/getting-started/)）；sqlc `sql_package` 配置项（[docs.sqlc.dev config](https://docs.sqlc.dev/en/stable/reference/config.html)）。

### 4.2 方言适配的真实边界

这一维度最能区分"营销话术"和"实际能力"：

| 能力 | bun | ent | GORM | sqlc | jet | upper/db | xorm |
|---|---|---|---|---|---|---|---|
| 占位符自动转换 | ✅ | ✅ | ✅ | ❌ 手写 | ✅ 生成期 | ✅ | ✅ |
| 标识符引用 | ✅ | ✅ | ✅ | ⚠️ 手写 | ✅ | ✅ | ✅ |
| upsert 跨库 | ⚠️ `Ignore()` 跨库；`On(...)` 需按 `HasFeature` 分支 | ✅ `OnConflict` 自动生成 `ON CONFLICT` / `ON DUPLICATE KEY` | ✅ `clause.OnConflict` 自动翻译 | ❌ | ❌ 分方言 API | ❌ 无 | ❌ 无统一 |
| RETURNING 跨库 | ⚠️ 仅 PG/SQLite（`InsertReturning`/`UpdateReturning`/`DeleteReturning`），MySQL 无 | ⚠️ 内部对 PG 用 RETURNING、MySQL 用 LastInsertId，用户层无"更新即返回"API | ⚠️ `clause.Returning` 需数据库支持（PG/SQLite≥3.35/SQLServer） | ❌ | ⚠️ 仅 PG 包 | ❌ | ❌ |

**关键事实（bun 官方文档原文精神）**：bun 在驱动文档里直接给出了"按能力分支"的示例——`db.HasFeature(feature.InsertOnConflict)` 走 `CONFLICT`，`db.HasFeature(feature.InsertOnDuplicateKey)` 走 `DUPLICATE KEY`，并列出 `InsertReturning` 仅 PG/SQLite、`UpdateReturning`/`DeleteReturning` 仅 PG。也就是说 **bun 把"upsert/RETURNING 的方言差异"留给了使用者**，它统一的是占位符、引用、查询构建与扫描。来源：[bun Drivers and dialects](https://bun.uptrace.dev/guide/drivers.html)、[bun INSERT/Upsert](https://bun.uptrace.dev/guide/query-insert.html)。

**GORM 的 upsert 是自动翻译的**：同一段 `clause.OnConflict`，PG 生成 `ON CONFLICT ... DO UPDATE`，MySQL 生成 `ON DUPLICATE KEY UPDATE`；但 `clause.Returning` 明确"只在支持的数据库上生效"。来源：[GORM Create](https://gorm.io/docs/create.html)、[GORM Update](https://gorm.io/docs/update.html)。

**ent 的 upsert 也自动翻译**（`OnConflict` 生成 `ON CONFLICT` 或 `ON DUPLICATE KEY`）。来源：[ent CRUD](https://entgo.io/docs/crud/)、[ent Upsert API](https://entgo.io/blog/2021/08/05/announcing-upsert-api/)。

> 对本仓库的直接含义：现有 `Create` 采用"INSERT 后按 ID 回查"的写法（[store.go](../backend/internal/repo/mysql/store.go#L81-L91)），这本身就是跨库最稳的模式——不依赖 RETURNING。迁移到 bun/GORM 时应保留该模式，而不是改用 `Returning`。

### 4.3 错误归一

| 方案 | 记录不存在 | 唯一冲突 | 外键 | 死锁 | 超时 |
|---|---|---|---|---|---|
| bun | 驱动原生 `sql.ErrNoRows` | ❌ 需解析 `*pgconn.PgError`(23505) / `*mysql.MySQLError`(1062) | ❌ | ❌ 40P01 / 1213 | ❌ 57014 / 3024 |
| ent | ✅ `ent.IsNotFound` | ✅ `ent.IsConstraintError` | ✅ 同左 | ❌ | ❌ |
| GORM | ✅ `ErrRecordNotFound` | ⚠️ `TranslateError` 后 `ErrDuplicatedKey` | ⚠️ `ErrForeignKeyViolated` | ❌ | ❌ |
| sqlc / jet / go-cloud / Dapr | ❌ | ❌ | ❌ | ❌ | ❌ |
| upper/db | ⚠️ `db.ErrNoMoreRows` | ❌ | ❌ | ❌ | ❌ |
| xorm / go-zero | ❌ | ❌ | ❌ | ❌ | ❌ |
| **本仓库** | ✅ `repo.ErrNotFound` | ✅ `repo.ErrAlreadyExists`（仅 MySQL 1062 与 PG 23505） | ❌ | ❌ | ❌ |

依据：[GORM Error Handling](https://gorm.io/docs/error_handling.html)（`TranslateError` 只列出 `ErrDuplicatedKey`、`ErrForeignKeyViolated`；"Handling Error Codes" 段落给的仍是 MySQL 1062 手动解析）；`ent.IsConstraintError` 见 ent 官方博客示例；bun 文档未提供跨库错误码常量。

**结论：错误归一没有现成答案，必须自建。** 这是所有候选的共同空白，也是本项目最应该沉淀的一层。

### 4.4 迁移

| 方案 | 版本化 | 多方言 | 已发布不可变 | 说明 |
|---|---|---|---|---|
| bun/migrate | ✅ `bun_migrations` 表 | ⚠️ | ❌ | Go 迁移可写分支；SQL 迁移是方言文本，一份 SQL 不能同时喂 PG/MySQL；无 checksum |
| ent + Atlas | ✅ | ✅ | ✅ | `atlas.sum` 校验迁移目录，改动历史文件直接报 checksum error |
| GORM | ❌ | ❌ | ❌ | 内置 `AutoMigrate` 非版本化；官方文档建议切 Atlas 或 gormigrate |
| sqlc / jet / upper/db / go-zero / xorm | ❌ | ❌ | ❌ | 均不管版本化（xorm 的 `Sync2` 是结构同步，不是迁移） |
| Atlas（独立） | ✅ | ✅ | ✅ | `atlas.sum` + `migrate lint`（破坏性变更分析） |
| **本仓库** | ⚠️ | ⚠️ | ⚠️ | PG 与 MySQL 两套迁移目录分别单调追加（MySQL 从压缩快照起点维护）；不可变性靠 tag 闸门脚本，非文件级校验 |

依据：[bun Migrations](https://bun.uptrace.dev/guide/migrations.html)、[ent Versioned Migrations](https://entgo.io/docs/versioned-migrations/)、[Atlas Migration Directory Integrity](https://atlasgo.dev/concepts/migration-directory-integrity)、[Atlas `migrate hash`](https://atlasgo.io/versioned/new)、[GORM Migration / Atlas 集成](https://gorm.io/docs/migration.html)、[Atlas lint analyzers](https://atlasgo.io/lint/analyzers)。

> 本仓库已有事实：`backend/migrations/`（PG）与 `backend/migrations/mysql/` 各自维护单调迁移链；MySQL 从压缩快照起点追加，后续版本补齐手机号/邮箱清洗、索引与标识列大小写语义。结构比对已进 CI 且跑绿（`db-parity`，information_schema dump）；双引擎行为回放已接入同一闸门、待推送后 CI 首次验证。迁移内容仍是两份手写方言文本、无 checksum。

### 4.5 多数据源

所有候选都只做到"多实例"，没有开箱的"按名注入"：

| 方案 | 多库并存 | 按名获取 | SQL + 缓存一体 |
|---|---|---|---|
| bun / ent / GORM / upper/db / xorm | ✅ 多个连接对象 | ❌ 需自建 registry | ❌ |
| go-zero | ✅ 多个 `SqlConn` | ⚠️ 配置多实例 | ✅ `sqlc.CachedConn`（cache-aside + Redis） |
| Dapr | ✅ | ✅ component 名 | ❌（KV） |

依据：[go-zero `sqlc.CachedConn`](https://pkg.go.dev/github.com/zeromicro/go-zero/core/stores/sqlc)。

> 对本仓库：`internal/app/app.go` 已经在装配层创建 `storage` 与 `rdb` 两个对象（[app.go](../backend/internal/app/app.go#L60-L102)），"按名注入"最自然的落点就在这一层，不需要框架介入。

### 4.6 成熟度

| 方案 | Stars | 许可 | 维护信号 | 生产使用 |
|---|---|---|---|---|
| GORM | 38.4k | MIT | 持续发版，文档 2026-10 更新 | 最广泛 |
| go-zero | 31.2k | MIT | 2026-12 仍有提交，v1.11.0（2026-11） | 中文社区大量微服务 |
| Dapr | 25.0k | Apache-2.0 | CNCF 项目 | 有生产使用，但非 SQL 层 |
| ent | 16.3k | Apache-2.0 | Meta 起源，持续维护 | 广泛（含图查询场景） |
| sqlc | 15.3k | MIT | 活跃 | 广泛 |
| go-cloud | 9.7k | Apache-2.0 | 自述 alpha，且"只维护既有 API/driver，不倾向接受新 driver" | 不建议用于新项目 |
| Atlas | 6.9k | Apache-2.0 | 活跃（Ariga 商业支持） | 广泛 |
| bun | 5.0k | BSD-2-Clause | 2026-11 仍有提交 | Uptrace 自家产品 |
| jet | 3.8k | Apache-2.0 | 2026-11 仍有提交 | 中等 |
| upper/db | 3.7k | MIT | 2026-11 有提交，165 open issues | 中等 |

Stars 与许可取自各仓库 GitHub API（2026-12-01 读取）；go-cloud 的状态结论取自其 README 的 "Project status" 段落。

## 5. 逐候选结论与依据

### bun —— 推荐主选

- **满足**：`bun.IDB` 统一 `Exec/Query/QueryRow` 与查询构建；`bun.Tx` 实现同一接口；`RunInTx` 提供事务闭包；`bun.NewDB(sqldb, dialect.New())` 让方言成为启动参数 → 满足第 1、2 条。
- **部分满足**：占位符与标识符引用自动处理；**upsert 需要 `HasFeature` 分支**；**RETURNING 仅 PG/SQLite** → 第 3 条只能算部分。
- **缺失**：统一错误码（无）；迁移无 checksum（不可变性靠 CI 自建）；多数据源无按名注册。
- **依据**：[bun 官网 "Database Agnostic"](https://bun.uptrace.dev/)、[Drivers and dialects（含 feature 表）](https://bun.uptrace.dev/guide/drivers.html)、[INSERT/Upsert](https://bun.uptrace.dev/guide/query-insert.html)、[Migrations](https://bun.uptrace.dev/guide/migrations.html)、[pkg.go.dev IDB/RunInTx](https://pkg.go.dev/github.com/uptrace/bun)。
- **适合理由**：它的抽象切口（IDB + 查询构建 + 扫描）与现有 `repo.Storage` 接口最贴合，改动集中在 `internal/repo` 内部，service/handler 不动。

### ent —— 备选（看重 schema 约束时）

- **满足**：`ent.Open(dialect.Postgres|MySQL|SQLite, dsn)` 运行时切方言；`OnConflict` 自动生成两种 upsert；`IsConstraintError` 统一唯一/FK 冲突；Atlas 集成让迁移版本化、多方言、`atlas.sum` 可校验。
- **缺失**：UPDATE/DELETE 无 RETURNING 抽象；死锁/超时无错误码；缓存无内置 Redis 驱动（`entcache` 为外置项目）。
- **代价**：schema 必须用 ent DSL 重写（users / user_oauth / todos / admin_audit_logs），sqlc 整套删除，repo 实现改为 ent client。这是所有方案里改动最大的一种，但换来的是编译期字段/条件约束。
- **依据**：[Supported Dialects](https://entgo.io/docs/dialects/)、[Versioned Migrations](https://entgo.io/docs/versioned-migrations/)、[CRUD / Upsert](https://entgo.io/docs/crud/)、[Upsert API 与 IsConstraintError](https://entgo.io/blog/2021/08/05/announcing-upsert-api/)、[ent.Open 示例](https://entgo.io/docs/tutorial-setup/)。

### GORM —— 可用，但迁移与错误码要外挂

- **满足**：`*gorm.DB` 统一入口，`db.Transaction` 事务；PG/MySQL/SQLite/SQLServer 方言；`clause.OnConflict` 自动翻译 upsert。
- **部分满足**：`TranslateError` 只覆盖唯一、外键、CHECK 三类；RETURNING 受数据库限制；死锁/超时需要自己解析驱动错误（官方"Handling Error Codes"示例只写了 MySQL）。
- **缺失**：内置迁移只有 `AutoMigrate`（非版本化），官方直接建议切到 Atlas / gormigrate。
- **依据**：[Error Handling](https://gorm.io/docs/error_handling.html)、[Migration（Atlas 集成章节）](https://gorm.io/docs/migration.html)、[Create（OnConflict 翻译）](https://gorm.io/docs/create.html)、[Update（Returning 限制）](https://gorm.io/docs/update.html)。

### sqlc —— 不满足第 1、2 条，属于结构性不匹配

- sqlc 的 `engine` 是 `sql` 配置块的属性（`postgresql` / `mysql` / `sqlite`），每个 engine 生成一套代码；`sql_package` 还决定生成 `pgx/v5` 还是 `database/sql` 版本。**这不是运行时切换，而是编译期分叉。**
- 它不执行 SQL、不做错误归一、不管迁移（schema 只是输入）。
- 结论：可继续作为"单方言复杂只读查询"的补充，但不能作为"改配置就换库"的方案。
- 依据：[sqlc Config reference（engine / sql_package）](https://docs.sqlc.dev/en/stable/reference/config.html)、[Database and language support](https://docs.sqlc.dev/en/v1.28.0/reference/language-support.html)。

### jet —— 类型安全，但方言写死在类型里

- 支持 PG / MySQL / MariaDB / SQLite / CockroachDB，但各自是独立包（`jet/postgres`、`jet/mysql`）；生成的表/列类型与方言绑定，同一份业务代码无法跨库编译。
- 不提供版本化迁移，也没有统一错误码。
- 依据：[jet pkg.go.dev（支持的引擎）](https://pkg.go.dev/github.com/go-jet/jet/v2)、[jet/mysql 独立包](https://pkg.go.dev/github.com/go-jet/jet/v2/mysql)。

### upper/db —— 抽象对了，细节缺

- `db.Session` 统一 `Exec/Query/QueryRow`，`sess.SQL()` 提供 builder，`sess.Tx(fn)` 事务，适配器覆盖 PG/MySQL/SQLite/Cockroach/MSSQL/Mongo → 第 1、2 条成立。
- 但**没有统一 upsert、没有 RETURNING 抽象、没有版本化迁移**，错误也只有 `ErrNoMoreRows`。
- 依据：[upper.io v4 Getting Started](https://upper.io/v4/getting-started/)、[GitHub upper/db](https://github.com/upper/db)。

### go-cloud —— 不是数据访问层

- 定位是云资源可移植层（blob / pubsub / runtimevar / docstore / secrets），SQL 侧只有 `mysql`、`postgres` 的连接 URL opener（返回 `*sql.DB`），没有查询抽象；无 SQLite、无 Redis 缓存层。
- README 明确："APIs are still in alpha"、"unlikely to accept new [drivers]"。
- 依据：[google/go-cloud README](https://github.com/google/go-cloud)、[pkg.go.dev/gocloud.dev](https://pkg.go.dev/gocloud.dev)。

### Dapr —— KV 语义，官方明确不覆盖关系数据

- 状态管理是 key/value API；微软官方文档原文："Dapr state management offers a key/value API. The feature doesn't support relational or graph data storage."
- 事务是"多 item 原子写"（依赖底层 store 支持 ACID），不是 SQL 事务，也没有 SQL 查询语言（state query API 仍是 alpha，且官方说明"不是完整查询语言的替代"）。
- 唯一可借鉴点：按 component 名注入数据源。
- 依据：[Dapr State management](https://docs.dapr.io/developing-applications/building-blocks/state-management/_print/)、[Microsoft Learn: The Dapr state management building block](https://learn.microsoft.com/EN-US/dotnet/architecture/dapr-for-net-developers/state-management)。

### xorm（补充）—— 能切库，但缺口相同

- `NewEngine(driverName, dsn)` 支持 MySQL / PostgreSQL / SQLite / MSSQL / Oracle / TiDB，`Engine`/`Session` 统一入口。
- 但迁移只有 `Sync2`（结构同步，非版本化），无统一错误码，无跨库 upsert/RETURNING 抽象。
- 依据：[xorm.io](https://xorm.io/)、[pkg.go.dev/xorm.io/xorm](https://pkg.go.dev/xorm.io/xorm)。

### go-zero（补充）—— 唯一"SQL + 缓存"一体，但代价是换框架

- `sqlx.SqlConn` 提供 `ExecCtx / QueryRowCtx / QueryRowsCtx / TransactCtx`，`NewSqlConn(driverName, datasource)` 支持多 driver；`core/stores/sqlc.CachedConn` 把 Redis cache-aside 直接包进数据访问。
- 但：MySQL 是一等公民，PostgreSQL 需借助 sqlbuilder 方言，**SQLite 未见官方一等支持**；无内置版本化迁移；引入意味着从 gin 迁到 go-zero 的 rest/rpc 体系。
- 依据：[go-zero stores/sqlx](https://pkg.go.dev/github.com/zeromicro/go-zero/core/stores/sqlx)、[go-zero stores/sqlc（CachedConn）](https://pkg.go.dev/github.com/zeromicro/go-zero/core/stores/sqlc)。

### 脚手架模板 —— 借架构，不借数据层

- **go-clean-arch**：README 要求"run article.sql in your mysql"，单库绑定，数据层是 `database/sql`/sqlx，没有方言抽象。
- **evrone/go-clean-template**：PostgreSQL 单库，迁移靠 `go run -tags migrate ./cmd/app`（自动迁移），无多方言。
- **wild-workouts-go-ddd-example**：`internal/trainings/adapters/trainings_firestore_repository.go` —— 用的是 Firestore（NoSQL），且定位是 DDD 教学示例。
- 结论：它们的价值在分层与接口边界，不在"配置化换库"。
- 依据：[bxcodec/go-clean-arch](https://github.com/bxcodec/go-clean-arch)、[evrone/go-clean-template](https://github.com/evrone/go-clean-template)、[wild-workouts-go-ddd-example](https://github.com/ThreeDotsLabs/wild-workouts-go-ddd-example)（adapters 目录下的 `trainings_firestore_repository.go`）。

### Atlas（补充，只解决迁移）—— 建议单独引入

- 多方言版本化迁移、`atlas.sum` 完整性校验（改动已发布迁移会直接 checksum error）、`migrate lint` 破坏性变更分析、可与 GORM/ent 的 schema 对接。
- 它不提供运行时数据访问，所以是"组合件"而非"候选方案"。
- 依据：[Migration Directory Integrity File](https://atlasgo.dev/concepts/migration-directory-integrity)、[Manual Migrations / `migrate hash`](https://atlasgo.io/versioned/new)、[Migration Analyzers](https://atlasgo.io/lint/analyzers)。

## 6. 与本仓库的兼容成本

现状事实（可直接核对）：

| 项 | 事实 |
|---|---|
| 仓储入口 | `repo.Storage` 接口已存在，含 `Users/OAuth/Todos/Audit/Ping/Close` + `WithUserOAuthTx`（[store.go](../backend/internal/repo/store.go)、[tx.go](../backend/internal/repo/tx.go)） |
| PG 实现 | 约 520 行（`pg/` 目录），依赖 `sqlcgen.Queries`（[pg/store.go](../backend/internal/repo/pg/store.go)） |
| MySQL 实现 | 300 行单文件，手写 `?` 占位符、`CURRENT_TIMESTAMP(6)`、派生表绕 MySQL 1093、1062 错误映射（[mysql/store.go](../backend/internal/repo/mysql/store.go)） |
| sqlc 资产 | 4 个查询文件（157 行）、6 个生成文件（754 行）、`sqlc.yaml` 列了 7 个 schema 文件 |
| 迁移 | PG 7 个版本；MySQL 3 个版本（压缩快照起点，对齐 PG 终态） |
| 错误 | 仅 `ErrNotFound` / `ErrAlreadyExists` / `ErrLastAdmin`（[errors.go](../backend/internal/repo/errors.go)） |
| 装配 | `app.go` 按 `cfg.DBDriver` 二选一（[app.go](../backend/internal/app/app.go#L66-L87)） |
| Redis | 独立 `internal/store/redis.go`，与 SQL 无耦合 |

各方案接入成本（改动面，按影响模块计）：

| 方案 | 需改动 | 需删除 | 服务层是否受影响 | 综合 |
|---|---|---|---|---|
| **bun** | `repo/pg` + `repo/mysql` 合并为单一实现；`repo/store.go` 适配；`app.go` 装配；integration test 参数化 | sqlc 生成代码（可保留 PG-only 只读） | 否（接口不变） | **中** |
| **ent** | 新增 `ent/schema`（4 张表 DSL）；`repo/*` 全部重写；`app.go`；测试 | sqlc 全套 + 手写 SQL | 否（接口不变） | **大** |
| **GORM** | 模型 struct + tag；`repo/*` 重写；`app.go`；迁移改造（Atlas/gormigrate） | sqlc 全套 | 否 | **中大** |
| **upper/db** | `repo/*` 重写（API 差异大）；迁移第三方化 | sqlc + 手写 SQL | 否 | 中 |
| **go-zero** | 框架替换（gin → go-zero rest）、配置格式、handler 层 | gin 相关、repo 双实现 | **是** | **大** |
| **保留 sqlc + 双实现** | 仅补 MySQL 迁移与错误码 | — | 否 | 小，但**目标不达成** |

## 7. 推荐组合与落地顺序

### 组合 A（首选）：bun + Atlas + 自建错误归一 + 现有 go-redis

```
handler → service → repo.Storage（不变）
                        └── bunStore{bun.IDB}
                              ├── bun.NewDB(sql.DB, pgdialect|mysqldialect|sqlitedialect)  ← 只由配置决定
                              ├── dialectx：Upsert / Now / LimitOffset / Returning 收敛
                              └── errorx：pgconn / mysql / sqlite → 领域错误码
迁移：Atlas（atlas.sum + migrate lint）    缓存：go-redis（不进 SQL 抽象）
```

落地顺序（每一步都可独立合入）：

1. **迁移双轨收尾**：MySQL 侧已用压缩快照 + 清洗迁移对齐 PG 终态，结构比对已在 CI 跑绿，行为回放已接入 `db-parity`、待 CI 验证。剩余缺口是 checksum 与多方言生成——用 Atlas 接管新增迁移（`atlas.sum` + CI `migrate validate`），不再手写第二套 DDL。这一步与 ORM 选型解耦，收益立即兑现。
2. **扩展错误归一**：在 `internal/repo/errors.go` 增加 `ErrConflict` / `ErrDeadlock` / `ErrTimeout`，统一从 `*pgconn.PgError`（23505/40P01/57014）、`*mysql.MySQLError`（1062/1213/3024）、sqlite 约束错误映射。先让现有两套实现共用这个映射，消除口径漂移。
3. **引入 bunStore**：新增单一 `bun` 实现，`repo.Storage` 接口不变；把 `pg`/`mysql` 两套实现降级为"仅测试对照"，随后删除。
4. **收敛方言差异**：新增 `internal/repo/dialectx`，只放四类助手：`UpsertClause()`、`NowExpr()`、`ReturningSupported()`、`InsertThenReadBack()`。业务 repo 只能调助手，不写 `ON CONFLICT` / `DUPLICATE KEY` 字面量。
5. **测试参数化**：现有 pg/mysql 集成测试合并为一套 suite，按 DSN 参数化跑（testcontainers 已在依赖中）。
6. **sqlc 处置**：要么删除，要么限定为"仅 PG、只读、复杂报表查询"并在包注释里写死该约束——否则会重新长出第二套方言代码。

### 组合 B（备选）：ent + Atlas

仅在以下条件成立时选它：团队接受 schema 用 ent DSL 维护、需要编译期字段/条件约束与关系图遍历、且愿意删除 sqlc。它能同时满足第 1、2、3（upsert）、4（部分）、5（完整）条，是"能力最完整"的方案，但迁移成本最高。

### 明确不推荐的组合

- **sqlc + 手写双实现**：现状，结构已由 `db-parity` 闸门对齐、行为回放待 CI 验证，但两套方言 SQL 与双实现仍是长期维护成本。
- **jet / upper/db 作为切换层**：前者类型与方言绑定，后者缺 upsert/迁移/错误码。
- **go-cloud / Dapr 承担数据访问**：一个是云资源抽象，一个是 KV 运行时，均不覆盖关系查询。
- **为换库而引入 go-zero**：收益（缓存一体）不抵框架迁移成本。

## 8. 还缺什么（无论选谁都要自建）

| 缺口 | 现状 | 建议 |
|---|---|---|
| 统一错误码 | 所有候选都没有死锁/超时归一；本仓库只有 3 个错误 | 自建 `errorx`：唯一冲突、死锁、超时、连接失败四类，覆盖三种方言错误源 |
| 已发布迁移不可变 | bun/GORM/goose/golang-migrate 均无 checksum；本仓库靠 tag 闸门 | 用 Atlas `atlas.sum` + CI `migrate validate`；保留 tag 闸门作为第二道防线 |
| 多方言 DDL 不漂移 | MySQL 3 个迁移 / PG 7 个；结构闸门（`dbparity`）已绿，行为闸门已接入、待 CI 验证，但仍手写两套 DDL、无生成与 checksum | 用 Atlas `migrate diff` 从同一 desired state 生成两套 DDL，禁止手写第二套 |
| upsert / RETURNING 跨库 | bun 需 feature 分支；MySQL 无 RETURNING | 统一封装为 `dialectx.Upsert` / `InsertThenReadBack`，业务层不感知 |
| SQL + 缓存一致性与按名注入 | 无框架级方案（除 go-zero） | 在 `app.go` 装配层建 registry：`map[string]*bun.DB` + `map[string]redis.UniversalClient`；缓存一致性由 service 层显式处理，不塞进 SQL 抽象 |

## 9. 来源

- bun：[官网](https://bun.uptrace.dev/) · [Drivers and dialects](https://bun.uptrace.dev/guide/drivers.html) · [INSERT/Upsert](https://bun.uptrace.dev/guide/query-insert.html) · [Migrations](https://bun.uptrace.dev/guide/migrations.html) · [pkg.go.dev](https://pkg.go.dev/github.com/uptrace/bun) · [GitHub](https://github.com/uptrace/bun)
- ent：[Supported Dialects](https://entgo.io/docs/dialects/) · [Versioned Migrations](https://entgo.io/docs/versioned-migrations/) · [CRUD](https://entgo.io/docs/crud/) · [Upsert API](https://entgo.io/blog/2021/08/05/announcing-upsert-api/) · [Setting Up](https://entgo.io/docs/tutorial-setup/) · [GitHub](https://github.com/ent/ent)
- GORM：[Error Handling](https://gorm.io/docs/error_handling.html) · [Migration](https://gorm.io/docs/migration.html) · [Create](https://gorm.io/docs/create.html) · [Update](https://gorm.io/docs/update.html) · [GitHub](https://github.com/go-gorm/gorm)
- sqlc：[Config reference](https://docs.sqlc.dev/en/stable/reference/config.html) · [Language support](https://docs.sqlc.dev/en/v1.28.0/reference/language-support.html) · [GitHub](https://github.com/sqlc-dev/sqlc)
- jet：[pkg.go.dev](https://pkg.go.dev/github.com/go-jet/jet/v2) · [jet/mysql](https://pkg.go.dev/github.com/go-jet/jet/v2/mysql) · [GitHub](https://github.com/go-jet/jet)
- upper/db：[Getting Started](https://upper.io/v4/getting-started/) · [GitHub](https://github.com/upper/db)
- go-cloud：[README / Project status](https://github.com/google/go-cloud) · [pkg.go.dev](https://pkg.go.dev/gocloud.dev)
- Dapr：[State management](https://docs.dapr.io/developing-applications/building-blocks/state-management/_print/) · [Microsoft Learn](https://learn.microsoft.com/EN-US/dotnet/architecture/dapr-for-net-developers/state-management) · [GitHub](https://github.com/dapr/dapr)
- go-zero：[stores/sqlx](https://pkg.go.dev/github.com/zeromicro/go-zero/core/stores/sqlx) · [stores/sqlc](https://pkg.go.dev/github.com/zeromicro/go-zero/core/stores/sqlc) · [GitHub](https://github.com/zeromicro/go-zero)
- xorm：[官网](https://xorm.io/) · [pkg.go.dev](https://pkg.go.dev/xorm.io/xorm)
- 模板：[bxcodec/go-clean-arch](https://github.com/bxcodec/go-clean-arch) · [evrone/go-clean-template](https://github.com/evrone/go-clean-template) · [wild-workouts-go-ddd-example](https://github.com/ThreeDotsLabs/wild-workouts-go-ddd-example)
- Atlas：[Directory Integrity](https://atlasgo.dev/concepts/migration-directory-integrity) · [Manual Migrations](https://atlasgo.io/versioned/new) · [Migration Analyzers](https://atlasgo.io/lint/analyzers) · [GitHub](https://github.com/ariga/atlas)
