# 数据库能力层选型短评：关系型 bun vs upper/db，KV gokv vs 自封装

> 目标：脚手架提供「配置 → 连接 → 基础 query/delete/update → 事务/关闭」的统一入口；业务字段、表结构、业务 SQL 归使用者；优先复用成熟开源库。
>
> 评估日期：2026-12-02。仓库事实以当前代码为准；社区数据取各仓库 GitHub API 与 pkg.go.dev（2026-12-01/02 读取）。
>
> 实施状态：2026-12-03 起按 [ADR 0001](../adr/0001-bun-step2-slice.md) 执行，bun 双引擎单实现已按
> [ADR 0002](../adr/0002-bun-step3-4-boundaries.md) 落地。
>
> **状态：已归档（历史文档，2026-12-23）**。本文的「现状基线」是 2026-12-02 的评估时点快照，
> 文中 `repo/mysql`、`repo/sqlc`、`backend/sqlc.yaml` 等路径已随迁移删除，链接仅作历史记录；
> 当前实现见 [bunstore](../../backend/internal/repo/bunstore)，迁移证据见[迁移记录](db-migration-todos.md)。

## 0. 结论

| 层 | 推荐 | 不推荐 | 一句话理由 |
|---|---|---|---|
| 关系型统一入口 | **bun** | upper/db | bun 建立在 `database/sql` 之上，`*bun.DB` 与 `bun.Tx` 同时实现 `ExecContext/QueryContext/QueryRowContext`，可直接作为 sqlc `database/sql` 生成物的 `DBTX`；upper/db 需要 `Driver()` 类型断言，且维护面更重 |
| KV 统一入口 | **自封装最小接口 + go-redis/goleveldb 驱动** | gokv | gokv 接口无 context、无 TTL、不能注入已有 Redis 客户端，且仍是 `v0.x`；与脚手架现有的 Redis 配置/连接体系冲突 |
| sqlc 兼容策略 | 业务 SQL 保留；新模块用 `sql_package: database/sql` | 直接用当前 `pgx/v5` 生成物接 bun | 当前 sqlc 的 `DBTX` 是 pgx 原生接口，bun 不实现；需新增一个 `database/sql` 生成目标，或分阶段迁移 |

> 本文只评「脚手架能力层」。若目标是让**业务 SQL 也随配置跨库**，参见 [db-abstraction-research.md](./db-abstraction-research.md)：那里的结论是 sqlc 不适合作为切换层。两者不矛盾——能力层统一连接、事务和基础 CRUD；业务 SQL 仍按方言由使用者维护。

## 1. 评估口径

| 维度 | 判定标准 |
|---|---|
| 扩展新数据库的成本 | 新增一个数据库要改几处：是否只需加驱动/方言，还是要写 adapter、DSN 解析、配置分支、测试 |
| 迁移路径 | 能否增量接入；是否要重写现有 sqlc/手写 SQL；是否影响 `repo.Storage`；schema 迁移工具是否要换 |
| 社区活跃度 | Stars、最近 push、最近发版、open issues、被引用模块数 |
| 与现有 sqlc 代码的兼容度 | 生成代码的 `DBTX` 能否直接接统一入口；事务内是否同接口；是否需要改 `sql_package` |

现状基线（与选型直接相关）：

- sqlc 仅为 PostgreSQL 生成，`sql_package: pgx/v5`（`backend/sqlc.yaml`，迁移后已删除）。
- 生成的 `DBTX` 是 pgx 原生签名：`Exec(...) (pgconn.CommandTag, error)`、`Query(...) (pgx.Rows, error)`、`QueryRow(...) pgx.Row`（`repo/sqlc/gen/db.go`，迁移后已删除）。
- 装配层按 `cfg.DBDriver` 二选一：PG 走 `pgxpool`，MySQL 走 `*sql.DB`（[app.go](../../backend/internal/app/app.go#L60-L90)）。
- 配置校验目前只允许 `postgres`、`mysql`（[config.go](../../backend/internal/config/config.go#L265-L272)）。
- MySQL 仓储已是 `database/sql` + 手写 `?` 占位符（`repo/mysql/store.go`，迁移后已删除）；Redis 使用 go-redis v9（[redis.go](../../backend/internal/store/redis.go#L19-L52)）。
- 应用层契约 `repo.Storage` 不依赖具体驱动（[store.go](../../backend/internal/repo/store.go#L5-L13)、[tx.go](../../backend/internal/repo/tx.go#L5-L9)），这是低改造量的基础。

## 2. 关系型：bun vs upper/db

### 2.1 对比矩阵

| 维度 | bun | upper/db |
|---|---|---|
| 扩展新数据库的成本 | 官方支持 PostgreSQL、MySQL/MariaDB、MSSQL、SQLite、Oracle；新增受支持库只需 import 驱动 + dialect，`bun.NewDB(sqldb, dialect)` 一处切换。新增未支持方言要实现 `schema.Dialect`，成本高 | 适配器覆盖 PG、MySQL、MSSQL、SQLite、CockroachDB、Mongo；新增适配器要实现 `AdapterSession` 与 SQL 模板，成本同样高。各 adapter 有独立 `ConnectionURL` 类型，统一 DSN 需要逐库映射 |
| 迁移路径 | 包装既有 `*sql.DB`，可增量接入；`repo.Storage` 不变；schema 迁移可继续用现有 golang-migrate，不强制切 `bun/migrate` | 以 `Session`/`Collection` 为入口；现有 sqlc 代码要么改写成 upper/db 的 Builder/Collection API，要么经 `SQL()`/`Driver()` 旁路，迁移面更大；无版本化迁移 |
| 社区活跃度 | 5,010 stars；34 open issues；最近 push 2026-11-27；v1.3.0（2026-10-01）；1,366 个导入模块 | 3,661 stars；165 open issues；最近 push 2026-11-29；v4.10.0（2025-03-02）；117 个导入模块 |
| 与现有 sqlc 的兼容度 | `bun.IDB` 内嵌的 `IConn` 就是 `ExecContext/QueryContext/QueryRowContext`，返回 `sql.Result`/`*sql.Rows`/`*sql.Row`；`*bun.DB` 与 `bun.Tx` 都实现。sqlc 改用 `sql_package: database/sql` 后可直接传入 `sqlcgen.New(db)` / `sqlcgen.New(tx)` | `Session.Driver()` 返回 `interface{}`：非事务为 `*sql.DB`，事务内为 `*sql.Tx`（upper/db 源码 `internal/sqladapter/session.go`），需要类型断言；`Session.SQL()` 的 `QueryRow` 返回 `(*sql.Row, error)`，不是 sqlc 的 `DBTX` 签名 |

### 2.2 逐项说明

**扩展成本。** 两者的「新增一个完全未支持的数据库」都不便宜，差别在「已支持数据库的接入方式」：bun 是「一个 `*sql.DB` + 一个 dialect」，配置侧只需要 driver → dialect 的映射；upper/db 每个 adapter 自带 `ConnectionURL` 和 `Open`，脚手架要做一层 per-driver 的配置翻译。对 PG/MySQL 这类主流库，bun 的接入面更小。

**迁移路径。** bun 可以直接包住现有 `*sql.DB`，因此可以先接入新模块、再逐步迁移旧模块，`repo.Storage` 与 service/handler 不动。upper/db 的抽象更接近一套完整 DAL：一旦采用，业务侧要么使用它的 Collection/Builder，要么频繁使用 `SQL()`/`Driver()` 逃生口；与「业务 SQL 归使用者」的目标叠合度较低。schema 迁移方面两者都不强制替换 golang-migrate，打平。

**社区。** bun 的 open issues 更少、发版更新、被引用模块数约为 upper/db 的 10 倍。upper/db 仍在维护（2026-11 有提交），但 165 个 open issues 和 2025-03 的最近发版说明其响应与演进速度明显弱于 bun。

**sqlc 兼容（关键）。** 当前仓库的 sqlc 生成物是 `pgx/v5` 原生接口：

```go
// 当前 sqlcgen.DBTX
Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error)
Query(context.Context, string, ...interface{}) (pgx.Rows, error)
QueryRow(context.Context, string, ...interface{}) pgx.Row
```

而 bun 的 `IConn` 是 `database/sql` 签名：

```go
QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
```

两者不能直接互换。**bun 的兼容前提是 sqlc 使用 `sql_package: database/sql`**；在这个前提下，`*bun.DB` 和 `bun.Tx` 都直接满足 `DBTX`，事务内外可以使用同一个 `Queries` 类型。upper/db 即使改成 `database/sql` 生成物，也要先 `sess.Driver().(*sql.DB)` 或 `.(*sql.Tx)` 做类型分支，才能交给 sqlc，兼容度低一档。

> 边界：sqlc 是编译期按 engine 生成的。脚手架能统一的是连接、事务、基础 CRUD 和占位符（bun 会把 `?` 按方言格式化为 `$n`）；它不能把使用者的业务 SQL 变成跨方言可移植。upsert/RETURNING 仍由业务层按方言处理。

### 2.3 结论

**关系型统一入口选 bun。** 推荐把它定位为「连接/方言/事务/基础 CRUD 的运行时」，而不是强制业务使用 bun ORM：业务 SQL 仍可以是 sqlc、手写 SQL 或 bun 查询构建器，脚手架只负责把正确的句柄和事务传下去。

## 3. KV：gokv vs 自封装

### 3.1 对比矩阵

| 维度 | gokv | 自封装 |
|---|---|---|
| 扩展新后端的成本 | 已覆盖 Redis、LevelDB、bbolt、BadgerDB、Memcached、MongoDB 等；新增只需实现 `Set/Get/Delete/Close` 四个方法。但每个后端是独立 Go module，各有自己的 `Options` | 新增后端实现同一个最小接口；驱动层直接复用 go-redis、goleveldb；配置项由脚手架统一设计，不再为每个后端暴露一套 Options |
| 迁移路径 | 需要把现有 go-redis 调用替换成 `gokv.Store`；不能注入已有客户端，TTL/context 能力丢失，只能按调用点重写 | 增量接入：Redis adapter 直接复用现有 `redis.UniversalClient`，现有 session/cache 不动；新模块逐步使用 `kv.KV` |
| 社区活跃度 | 829 stars；45 open issues；最近 push 2025-11-20；v0.7.0（2024-01-28）；README 明确 `v0.x` API 不稳定 | 自维护；底层 go-redis 活跃，goleveldb 成熟（6,278 stars）但更新缓慢（最近 push 2024-05-14） |
| 与 sqlc 的兼容度 | 不适用（KV 不承载 sqlc） | 不适用 |

### 3.2 gokv 的具体缺口

- **接口无 context、无 TTL。** `Store` 只有 `Set(k, v)`、`Get(k, v) (found, err)`、`Delete(k)`、`Close()`；Redis 实现内部固定用 `context.Background()` + 默认 2s 超时，`Set` 的过期时间固定为 0。对 session、验证码、限流这类必须带 TTL 和请求 ctx 的场景不适用。
- **不能注入已有 Redis 客户端。** `redis.NewClient(Options)` 自己创建 `*redis.Client`，`Options` 只有 Address/Password/DB/Timeout/Codec；没有 TLS、连接池、读写超时、key prefix，也不能传入现有的 `redis.UniversalClient`。脚手架已经有一套 Redis 配置（[redis.go](../../backend/internal/store/redis.go#L11-L52)），接 gokv 会变成第二套连接与配置。
- **LevelDB 只有 Path/WriteSync/Codec。** 没有 TTL 语义；如果脚手架接口承诺 TTL，LevelDB 实现只能拒绝或自行加过期元数据，gokv 不解决这个问题。
- **错误直接透传。** README 明确不为统一错误码做映射；不同后端的错误类型不一致。
- **API 稳定性。** README 的 Project status 明确「API is not stable yet… v0.x.y 可能包含 breaking changes」。

### 3.3 自封装建议

只定义一个最小接口，把「能力扩展」留给可选接口，而不是把所有后端的差异塞进一个接口：

```go
type KV interface {
    Get(ctx context.Context, key string) ([]byte, bool, error)
    Set(ctx context.Context, key string, value []byte) error
    Delete(ctx context.Context, key string) error
    Close() error
}

// TTLKV 是可选能力：Redis 实现；LevelDB 不支持时返回 ErrTTLUnsupported。
type TTLKV interface {
    KV
    SetWithTTL(ctx context.Context, key string, value []byte, ttl time.Duration) error
}
```

实现建议：

- **Redis adapter**：构造函数接收现有 `redis.UniversalClient`，只做 `Get/Set/Del` 与 key prefix 拼接；连接、池、超时、TLS 全部沿用现有配置。
- **LevelDB adapter**：直接使用 `github.com/syndtr/goleveldb/leveldb`；`Set` 无 TTL，`TTLKV` 返回 `ErrTTLUnsupported`。
- **值边界**：接口用 `[]byte`，业务字段的序列化（JSON/Protobuf/gob）由使用者决定，脚手架不做业务字段映射。
- **错误归一**：至少定义 `ErrNotFound`、`ErrTTLUnsupported`、`ErrClosed` 三个稳定错误，驱动错误保留 `errors.Is/As` 链。

### 3.4 结论

**KV 统一入口选自封装，不引入 gokv。** 复用 gokv 的「四方法」设计思想即可；真正复用的是底层成熟驱动 go-redis / goleveldb，而不是中间抽象层。后续新增 bbolt/Badger 时，只需各加一个 adapter，不需要引入新的抽象框架。

## 4. 推荐架构

```text
config
 ├─ database.driver = postgres | mysql | sqlite
 │    └─ store.OpenSQL → *bun.DB
 │         ├─ bun.IDB：基础 CRUD、查询构建、事务（BeginTx/RunInTx）
 │         └─ *sql.DB / bun.Tx：业务 sqlc（database/sql）直接使用
 ├─ kv.driver = redis | leveldb
 │    └─ kv.Open → KV（Redis 复用现有 UniversalClient）
 └─ app.go：按配置装配；repo.Storage / service / handler 不变
```

职责边界：

| 脚手架负责 | 使用者负责 |
|---|---|
| 配置解析、DSN 归一化、连接池、Ping/Close | 表结构、索引、字段定义 |
| driver → dialect 切换、占位符格式化 | 业务 SQL、sqlc 查询、复杂方言特性 |
| 事务入口（`RunInTx`）、基础 CRUD 句柄 | upsert/RETURNING 等方言差异 |
| KV 的连接与基础 Get/Set/Delete | 值的序列化、key 设计、业务语义 |

## 5. 最小改造步骤

### 5.1 关系型（bun）

1. **新增连接工厂**：`backend/internal/store/sqldb.go`，提供 `OpenSQL(ctx, cfg, logger) (*bun.DB, error)`。按 `cfg.DBDriver` 选择 `pgdialect` / `mysqldialect` / `sqlitedialect`；PG 用 `pgx/v5/stdlib`（已有依赖）注册的 `database/sql` 驱动，MySQL 用现有 `go-sql-driver/mysql`；统一设置连接池参数。
2. **扩展配置**：`internal/config/config.go` 的 `Validate` 放开 `sqlite` 等 driver，`buildDatabaseURL` 增加对应分支；`database.driver` 保持唯一入口，不新增并行配置键。
3. **装配切换**：`internal/app/app.go` 用 `OpenSQL` 替换当前 PG/MySQL 二选一分支；`repo.Storage` 不变。PG 指标如仍用 `pgxpool` collector，可先保留旧路径；新路径用 `NewSQLDBCollector(bunDB.DB)`。
4. **sqlc 双目标**：`backend/sqlc.yaml` 保留现有 `pgx/v5` 块不动，新增一个 `sql_package: database/sql` 的块（如 `package: sqlcstd`、`out: internal/repo/sqlc/std`），供新模块使用。新模块在事务内用 `sqlcstd.New(tx)`，其中 `tx` 是 `bun.Tx`，直接满足 `DBTX`。
5. **先迁 MySQL（可选但收益快）**：现有 MySQL 仓储只依赖 `ExecContext/QueryContext/QueryRowContext`（`repo/mysql/store.go`，迁移后已删除），`*bun.DB` 已实现该接口。把 `NewStore` 的参数类型从 `*sql.DB` 放宽为现有 `executor` 接口（或直接收 `*bun.DB`），传入 `bunDB`，SQL 基本不动，用来验证多驱动配置。
6. **测试**：把现有 PG/MySQL 集成测试按 `DB_DRIVER` 参数化；新增一个「配置 → OpenSQL → 基础 CRUD → Close」的 smoke test。

> 不在第一步做的事：不重写 `repo/pg` 的 pgtype 转换、不删除 sqlc、不引入 `bun/migrate`（继续用 golang-migrate）。这些留到「确实需要单一句柄/单一事务」时再做。

### 5.2 KV（自封装）

1. **定义接口**：`backend/internal/kv/kv.go`，放入 `KV`、`TTLKV` 与 `ErrNotFound/ErrTTLUnsupported/ErrClosed`。
2. **Redis adapter**：`backend/internal/kv/redis.go`，构造函数接收 `redis.UniversalClient`，复用 `app.go` 已创建的 `rdb`；实现 key prefix 与 TTL。
3. **LevelDB adapter**：`backend/internal/kv/leveldb.go`，使用 `goleveldb`，`Set` 持久化，`TTLKV` 返回 `ErrTTLUnsupported`。
4. **配置与装配**：新增 `kv.driver`（`redis`/`leveldb`）与 `kv.leveldb.path`；`app.go` 中按配置创建 `KV`，只注入新模块，不迁移 `session.Store` 和 `authservice.NewRedisCacheStore`。
5. **测试**：Redis 用已有的 `miniredis`；LevelDB 用 `t.TempDir()`；覆盖 Get 未命中、Set/Delete、TTL 能力分支。

## 6. 风险与决策点

| 风险 | 说明 | 建议 |
|---|---|---|
| sqlc `pgx/v5` 与 `database/sql` 不能共用事务 | 当前 PG 仓储依赖 pgx 原生类型（`pgtype`、`pgx.Tx`），不能直接把 `bun.Tx` 传进去 | 第一阶段双目标：旧 PG 仓储继续 pgx，新模块用 `sqlcstd` + bun；需要合并时再单独做 pgtype 清理 |
| 「配置切库」被误解为「业务 SQL 可移植」 | sqlc 按 engine 编译，upsert/RETURNING 也有方言差异 | 在脚手架文档中写清：能力层只保证连接/事务/基础 CRUD；业务 SQL 按方言维护 |
| LevelDB 没有原生 TTL | 与 Redis 的 TTL 语义不一致 | 用可选 `TTLKV` 表达能力差异，不要在主接口里假装统一 |
| gokv 的 `v0.x` API | 升级可能 breaking；且无法复用现有 Redis 客户端与配置 | 不作为生产依赖；只借鉴接口形状 |
| upper/db 的维护面 | 165 open issues、最近发版 2025-03；与 sqlc 的兼容需要 `Driver()` 断言 | 不作为统一层；如已有 upper/db 代码，可保留在局部模块，不扩散 |
| bun 的依赖体积 | 引入 ORM 及方言包会增加依赖 | 只用连接/方言/事务/基础 CRUD；不强制业务使用 ORM 模型与迁移工具 |

## 7. 来源

- bun：[GitHub](https://github.com/uptrace/bun) · [pkg.go.dev](https://pkg.go.dev/github.com/uptrace/bun) · `bun.IDB`/`IConn` 源码（`query_base.go`） · `Tx` 方法集（`db.go`）
- upper/db：[GitHub](https://github.com/upper/db) · [pkg.go.dev v4.10.0](https://pkg.go.dev/github.com/upper/db/v4) · `Session`/`Driver()` 源码（`internal/sqladapter/session.go`）
- gokv：[GitHub](https://github.com/philippgille/gokv) · [pkg.go.dev](https://pkg.go.dev/github.com/philippgille/gokv) · [v0.7.0 Release](https://github.com/philippgille/gokv/releases/tag/release/v0.7.0) · Redis/LevelDB 实现源码
- goleveldb：[GitHub](https://github.com/syndtr/goleveldb)
- 仓库现状：[app.go](../../backend/internal/app/app.go) · [config.go](../../backend/internal/config/config.go) · [store/redis.go](../../backend/internal/store/redis.go)（评估时点的 `sqlc.yaml`、`sqlcgen/db.go`、`mysql/store.go` 已随迁移删除）
- 相关长文：[db-abstraction-research.md](./db-abstraction-research.md)

> 社区数据为 2026-12-01/02 读取的仓库元数据；stars、issue 数会随时间变化，选型结论主要依据维护趋势与接口能力，而非单点数字。
