# 声明式 schema（Atlas）

本目录是「迁移链在 HEAD 的期望结构」的声明式表达（`postgres.sql` / `mysql.sql`）。
**执行引擎仍是 golang-migrate**：生产与测试的 `migrate up/down` 行为不变，本目录只用于

- **漂移检查**：CI `Migrations` workflow 的 `drift` job 先用 golang-migrate 把迁移链
  真实回放到 PG/MySQL，再用 `atlas schema diff` 与声明文件比对，不一致即失败；
- **迁移生成**：按声明生成下一个版本迁移的 up/down 骨架，减少手写 DDL 的样板工作。

## 维护流程

1. 编辑 `postgres.sql` / `mysql.sql` 中的声明（两方言各自维护，不做跨方言转换）；
2. 目标库先迁到 HEAD（`make migrate-up`，MySQL 用 `make migrate-up DB_DRIVER=mysql`）；
3. 生成迁移：`make schema-gen NAME=<slug> DB_DRIVER=<postgres|mysql>`
   —— 在 `backend/migrations[/mysql]/` 写入下一个六位序号版本的 `*.up.sql` / `*.down.sql`
   （up = 库→声明，down = 声明→库），请人工评审后提交；
4. CI `drift` job 校验声明与迁移链一致；不一致（改了声明没生成迁移，或手写迁移含结构变更
   却没同步声明）会直接失败并打印差异语句。

新业务模块的首次建表：`make new-module NAME=<name>` 会同时生成两套迁移文件并把同构结构追加到本目录的两个声明文件中，无需再手工执行 `schema-gen`；生成后在有数据库的环境跑 `make schema-drift` 核对。后续字段变更仍按上面的声明 → `schema-gen` 流程。

本地检查随时可跑：`make schema-drift`（需要两库都迁到 HEAD；连接串可用
`PG_URL` / `PG_DEV_URL` / `MYSQL_URL` / `MYSQL_DEV_URL` 覆盖）。
注意 `MYSQL_URL` 是 **Atlas 的 host:port 形式**（`mysql://user:pass@host:port/db`），
不是 Go driver / golang-migrate 的 `DATABASE_URL` 形式；`tcp(host:port)` 会让 Atlas 的
url 解析直接报 invalid port（v1.4.0 实测），CI 里两种形式分别由 `MYSQL_MIGRATE_URL`
与 `MYSQL_URL` 承载。

## 手写迁移（custom migration）不参与生成

以下迁移是数据清洗/预检类的一次性动作，**不由本目录生成，也不要按声明回填**：

| 引擎 | 版本 | 内容 |
|------|------|------|
| PG | `000005_identity_canonical` | 历史邮箱清洗 + `users_email_lower_key` 表达式唯一索引（索引已体现在声明中） |
| PG | `000007_identity_canonical_phone` | DO 块预检 + 手机号清洗（纯数据） |
| MySQL | `000002_identity_canonical_phone` | 临时存储过程预检 + 手机号清洗（纯数据） |
| MySQL | `000003_identity_canonical_email` | 临时存储过程预检 + 邮箱清洗（纯数据） |
| MySQL | `000005_identity_collation` | 枚举预检 + 标识列改 `utf8mb4_bin` + CHECK 重建（结构部分已体现在声明中） |

规则：**纯数据迁移**回放后结构不变，漂移检查自然通过；**含结构变更的手写迁移**必须把
同样的结构同步进本目录声明，否则 `drift` job 会红。

## 工具与版本

- Atlas 版本以 [`.github/workflows/migrations.yml`](../../.github/workflows/migrations.yml)
  的 `ATLAS_VERSION` 为单一来源（CI 同时校验分发源 sha256）。建议使用和 CI 相同的官方发行版。
  若本机 `atlas version` 显示 `community version`，即使版本号相同，也可能对 PostgreSQL
  的 CHECK 表达式给出不同结果。先用 CI 同款发行版复核，不要直接改写历史迁移。
  两个本地脚本会对比本地 `atlas version` 并在不一致时警告——漂移判定依赖固定输出文案，
  版本漂移可能造成误报/漏报。
- `make schema-gen` 拒绝覆盖已存在的目标文件（序号算错/并发时保护已发布迁移）。
- 不引入 `atlas.sum`：Atlas 对 golang-migrate 目录的回放会按分号拆分语句，含临时存储过程的
  MySQL 迁移会被拆坏（v1.4.0 实测），故漂移检查以真实执行引擎（golang-migrate）的回放结果
  为准。迁移不可变性仍由 [`scripts/check_migrations_immutable.sh`](../../scripts/check_migrations_immutable.sh)
  逐一核对可达发布快照，并对 PR / 默认分支推送额外核对事件基准，见[部署手册](../../docs/deploy.md#迁移不可变闸门github-侧)。
- 与 dbparity 的关系：dbparity 是引擎 vs 引擎的结构断言；本目录是「期望结构 vs 实际迁移链」，
  两者互补，互不替代。
