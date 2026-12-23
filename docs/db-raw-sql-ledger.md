# raw SQL 台账（bunstore users/OAuth/Audit/Todos + 吊销统计 + test-only upsert）

- 状态：现行维护（双引擎迁移已于 2026-12-10 收口）；方言片段由 `dialect_*.go` 提供，bun 承载 users/OAuth/Audit/Todos；sqlc、`repo/pg` 与手写 `repo/mysql` 均已删除——本台账为 bunstore 生产片段 + test-only upsert 探针，新增方言时同步扩展方言表
- 相关：[ADR 0001](adr/0001-bun-step2-slice.md)、[ADR 0002](adr/0002-bun-step3-4-boundaries.md)、[多数据库支持方案](archive/db-strategy-proposal.md)

## 口径

- **整段 SQL 逃逸**：`NewRaw` 或绕过查询构造器直接 `Exec` 完整 SQL。生产 `bunstore` 不使用，
  复核命令见下。手写 MySQL legacy 已随 T3-7 删除（其历史行为由 conformance 与 T3-1 spike 固定，
  本表从未逐条登记）。
- **SQL 片段**：传给 bun 查询构造器的 SQL 字符串（`Where`/`Set`/`Join`/`On`/`Order`/`For`/`Returning`/`Column`/`ColumnExpr`）。
  本文件逐条登记，不把方言片段静默计入 0。T2-0 起生产 bunstore 不再使用 `Returning`；
  `updatedAtExpr`/`likeOp`/`likeEscapeClause`/`ciEqCond` 返回的片段与 `type:` tag 的 DML 编码由方言实现/审计，单列一节登记。
- 范围：生产 [`bunstore`](../backend/internal/repo/bunstore)（users + OAuth + Audit + Todos + 吊销统计）
  与 test-only upsert 探针。
- `Set` 的动态参数由 `updateUser`/`updateUserOn` 的调用方提供，下表按**调用方**登记；
  `Set(set, args...)` 本身只是透传，不单独计行。

复核命令（定位 builder 片段；链式调用的一行可能包含多个片段，下表按片段拆开登记）：

```bash
grep -RnE '(\.|^[[:space:]]+)(Where|Set|Join|On|Order|For|Returning|Column|ColumnExpr)\(' \
  backend/internal/repo/bunstore \
  backend/internal/repo/conformance/pgharness/upsert_test.go \
  backend/internal/repo/conformance/mysqlharness/upsert_test.go

# 整段 SQL 逃逸应为空
grep -RnE 'NewRaw' backend/internal/repo/bunstore
```

方言实现提供的 SQL 片段（builder 命令搜不到，单独复核）：

```bash
grep -RnE 'CURRENT_TIMESTAMP|ILIKE|lower\(' backend/internal/repo/bunstore/dialect*.go
```

`updateUser`/`updateUserOn` 的 `Set` 参数由调用方以字符串传入，grep 只命中透传点，
调用方片段（`UpdatePassword`/`UpdateProfile`/`UpdateRole`/`UpdateStatus`）需按下表人工核对。

## 生产片段：bunstore users/OAuth（PG/MySQL 通用）

| 位置 | 片段 | 说明 |
|------|------|------|
| `user_repo.go` `getUserByIDOn` | `id = ?` | 主键等值；Create/update 的统一回查也走它 |
| `user_repo.go` `GetByPhone` | `phone = ?` | 等值 |
| `user_repo.go` `UpdatePassword`（经 `updateUser`） | `password_hash = ?` | 等值赋值 |
| `user_repo.go` `UpdatePasswordIfUnchanged` | `password_hash = ?` / `updated_at = ...`（方言表达式） / `id = ?` / `password_hash = ?` | CAS 更新；`updated_at` 由 `dialect.updatedAtExpr()` 提供（见方言表） |
| `user_repo.go` `UpdateProfile`（经 `updateUserOn`） | `nickname = ?` / `avatar = ?` / `nickname = ?, avatar = ?` | 按 PATCH 实际提供的字段选择固定 SET 片段，不预读再整行回写；两者均省略时只读 |
| `user_repo.go` `List` | `created_at DESC, id DESC` | 同一创建时间按唯一 ID 降序，固定页边界 |
| `user_repo.go` `applyUserFilters` | `status = ?` | 等值过滤（List/Count 共用） |
| `user_repo.go` `UpdateRole`（经 `updateUserOn`） | `role = ?` | 等值赋值 |
| `user_repo.go` `UpdateStatus`（经 `updateUserOn`） | `status = ?` | 等值赋值 |
| `user_repo.go` `updateUserOn` | `updated_at = ...`（方言表达式） / `id = ?` | 统一写路径：Exec 后按 id 回查（ADR 0002 决策 3）；不拿 `RowsAffected` 判存在 |
| `user_repo.go` `lockActiveAdminIDs` | `role = ?` / `status = ?` / `Order("id")` / `For("UPDATE")` | LastAdmin 守卫；PG/MySQL 8 均支持 `FOR UPDATE`，锁顺序固定为 id，必须在事务内执行（`withAdminTx` 保证） |
| `oauth.go` `GetOAuth` | `provider = ?` / `open_id = ?` | 等值 |
| `oauth.go` `getOAuthByIDOn` | `id = ?` | `CreateOAuth` 的统一回查 |
| `oauth.go` `GetUserByOAuth` | `JOIN user_oauth AS o ON o.user_id = u.id` / `o.provider = ?` / `o.open_id = ?` | 显式 JOIN；表名/列名两引擎一致 |

## 生产片段：bunstore 方言相关（方言实现提供，MySQL 接入时必须处理）

片段来源列为两套方言实现（`dialect_pg.go` / `dialect_mysql.go`）；共享 repo 文件不区分引擎，
方言差异只经策略接口表达（ADR 0002 决策 2）。

| 位置 | 片段 | 来源 | MySQL 接入动作 |
|------|------|------|----------------|
| `user_repo.go` `GetByEmail` | `lower(email) = lower(?)` | `dialect_pg.go` `ciEqCond`；MySQL：`dialect_mysql.go` | 已实现（T3-2）：返回 `email = ?`——`email` 列是 ci 排序规则（见 [000005_identity_collation.up.sql](../backend/migrations/mysql/000005_identity_collation.up.sql)），不区分大小写且命中唯一索引；不包函数（`lower(col)` 会使唯一索引失效） |
| `user_repo.go` `List` 游标续页 | PG：`(created_at, id) < (?, ?)` | `dialect_pg.go` / `dialect_mysql.go` 的 `seekCreatedAtID` | MySQL 展开为 `created_at < ? OR (created_at = ? AND id < ?)`；整体与筛选条件相与，时间转 UTC，均使用 `idx_users_cursor` 对应的降序键 |
| `user_repo.go` `applyUserFilters` | `(phone ILIKE ? ESCAPE '\' OR email … OR nickname …)` | `dialect_pg.go` `likeOp` + `likeEscapeClause`；MySQL：`dialect_mysql.go` | 已实现（T3-2 / 2026-12-22）：MySQL 返回 `LIKE` 与 `ESCAPE '\\'`（MySQL 字面量里 `'\\'` 才是一个反斜杠，PG 反之）。关键字先由 `likePattern` 转义 `\ % _` 再拼 `%pattern%`，输入的 `%`/`_` 按字面匹配，不再触发全表扫；`phone`/`email`/`nickname` 目前是 ci 排序规则，语义与 `ILIKE` 对齐。若将来改成 `_bin` 排序规则，需改为 `LOWER(col) LIKE LOWER(?)` 并说明索引代价 |
| （非 SQL 片段）排序规则语义差 | ci 列 `josé@x.com = jose@x.com`、`'a ' = 'a'`；`_bin` 列 `'a ' = 'a'` | MySQL 排序规则 | ci 口径比 PG `lower()` 更宽：**accent-insensitive + PAD SPACE**——`=` 把重音变体视为同一邮箱（唯一索引更严，legacy 既有）、`LIKE` 折叠重音、尾随空格被忽略；`_bin` 列大小写敏感但同样 PAD SPACE（`open_id = ?` 忽略尾随空格）。T3-2 决策保留 ci；conformance 不覆盖，证据 `scripts/spike-mysql.sql` 第 4 节 |
| （非 SQL 片段）字符串 NUL | `'\x00'` 静默丢弃 | `mysqldialect@v1.3.0` `AppendString` | PG 服务端对 NUL 报错、legacy MySQL 走驱动参数化（二进制协议）原样保留；bun 化后 MySQL 侧自由文本（nickname/avatar 等）含 NUL 会丢字符。仅登记不校验（NUL 非正常输入） |
| `user_repo.go` `UpdatePasswordIfUnchanged` / `updateUserOn`、`todo_repo.go` `Update` | `CURRENT_TIMESTAMP` | `dialect_pg.go` `updatedAtExpr`；MySQL：`dialect_mysql.go` | 已实现（T3-2）：返回 `CURRENT_TIMESTAMP(6)`，保住列定义的微秒精度 |
| 写入路径（`Create`/`CreateOAuth`/`updateUserOn`） | 无 `RETURNING` | — | T2-0 已按 ADR 0002 决策 3 统一为客户端 UUID + 显式列 + Exec 回查，MySQL 分支无需再改造写路径 |

上表 MySQL 接入动作已由 T3-1（临时 MySQL 8.4 实例 + 临时 integration 测试）逐项实测：
client UUID/`CHAR(36)` 回读、无 `RETURNING` 的生成 SQL、`CURRENT_TIMESTAMP(6)` 微秒、
no-op UPDATE `RowsAffected=0` 而行仍在、ci 列 `=`/`LIKE` 大小写不敏感、`_bin` 列精确匹配、
1062 经 bun 保留 `*mysql.MySQLError`、`RunInTx(LevelReadCommitted)` + `FOR UPDATE` 阻塞 +
锁序反转 1213（重试成功）、`bun.DB.Close` 关闭共享句柄。事务探针注意：isolation 查
`information_schema.innodb_trx.trx_isolation_level`；驱动用 `SET TRANSACTION ... LEVEL`
（只作用下一事务），`@@transaction_isolation` 会话变量不会反映实际事务级别。

写入后果（已知语义，非回归）：INSERT 成功但按 id 回查失败时，调用返回错误而记录已落库——
与 legacy MySQL「先 INSERT 后回查」一致；调用方重试会命中原生唯一约束 → `ErrAlreadyExists`。
UPDATE 同理：更新已生效但回查失败会返回错误，重试幂等。

## 生产片段：bunstore Audit（T2-1 起）

| 位置 | 片段 | 说明 |
|------|------|------|
| `audit.go` `Create` | `INSERT INTO admin_audit_logs (id, operator_id, target_id, action, before_value, after_value)`（显式列） | 客户端 UUID；`created_at` 不进 INSERT（库默认）；append-only，无 UPDATE/DELETE；错误不包装（无 not-found 语义，与 legacy 一致）；`entry == nil` 直接报错 |

JSON 绑定是**模型级方言点**：`auditRow` 的 `before_value`/`after_value` 声明为
`bun:"...,type:jsonb"` + `json.RawMessage`。已核实 pinned bun 源码
（`schema/append_value.go` 的 `FieldAppender`/`AppendJSONValue`）：`type:json`
/`type:jsonb` 的 tag **参与 DML 编码**——字段值先 `json.Marshal` 再内联进 INSERT，
不是只影响 DDL。因此 `string` 会被再编码成 JSON 字符串（`"{\"role\":\"user\"}"`）、
`[]byte` 会被编码成 base64 字符串（`"eyJyb2xlIjoidXNlciJ9"`）；`json.RawMessage`
的 `MarshalJSON` 原样透传才是正确绑定。nil map 由 `encodeAuditValues` 编码为文本
`null`（JSON null，不是 SQL NULL）。T3-1 已实测 MySQL 侧：`mysqldialect.AppendJSON` 只做单引号双写与反斜杠双写，正确性
依赖默认 `sql_mode`（无 `NO_BACKSLASH_ESCAPES`）；默认 mode 下单引号、反斜杠、`\n`/`\t`、
NUL、双引号、unicode 逐组写读语义一致（SQL 函数与 bun Scan 两路分别验证）。该 `sql_mode`
是硬前置——`AppendString` 同样依赖反斜杠转义，坏 mode 会静默写坏含反斜杠的字符串入参；
T3-2 已实现 `factory.Open` MySQL 分支的 `verifyMySQLSessionMode`（DB 往返校验 `@@sql_mode`，
不满足即 fail-fast 并关闭句柄）。`type:jsonb` 在 MySQL 模型
上无需接缝；`nil` `json.RawMessage` 会落 JSON 文本 `null`（`JSON_TYPE='NULL'`），不会落 SQL NULL。

## 生产片段：bunstore Todos（T2-2 起）

| 位置 | 片段 | 说明 |
|------|------|------|
| `todo_repo.go` `CountByUserID` | `user_id = ?` | `COUNT(*)` 经 bun `Count`；去掉了 legacy PG 的 `::bigint`（`database/sql` 两引擎都扫描 int64）；无 not-found 语义，错误不包装 |
| `todo_repo.go` 和生成模块的 `ListByUserIDCursor` | `user_id = ?` / `seekCreatedAtID` / `created_at DESC, id DESC` / `LIMIT ?` | 严格续页边界与后台用户列表共用；使用 `(user_id, created_at DESC, id DESC)` 索引，不使用 COUNT 或 OFFSET |
| `todo_repo.go` `ListByUserIDPaginated` | `user_id = ?` / `created_at DESC, id DESC` / `LIMIT ? OFFSET ?` | 创建时间并列时按唯一 ID 降序；空集返回空切片；错误不包装 |
| `todo_repo.go` `GetByIDAndUserID` | `id = ?` / `user_id = ?` / `LIMIT 1` | 经 `wrapErr` → `ErrNotFound` |
| `todo_repo.go` `Create` | 显式列 `id, user_id, title` | 客户端 UUID；`created_at`/`updated_at` 不进 INSERT（库默认）；Exec 后按 `id + user_id` 回查（带租户守卫，镜像 legacy MySQL） |
| `todo_repo.go` `Update` | `title = ?` / `done = ?`（按非 nil 动态拼接）/ `updated_at = ...`（方言表达式） / `id = ?` / `user_id = ?` | PATCH 语义：只 SET 请求体中提供的列，两列都未提供时仅推进 `updated_at`；Exec 后回查；no-op 更新返回行，不用 `RowsAffected` 判存在 |
| `todo_repo.go` `Delete` | `id = ?` / `user_id = ?` | `RowsAffected == 0` → `ErrNotFound`（legacy PG 是 `RETURNING id`） |

写入后果（与 users 节同类，但重试语义不同）：CREATE 回查失败后调用方重试会生成新的
客户端 UUID → 产生重复行（todos 除主键外无业务唯一键，legacy MySQL 同语义），
不是 `ErrAlreadyExists`；UPDATE 回查失败重试幂等。

## 会话吊销补偿统计

`pending_revocation.go` 的 `Counts` 使用 bun `ColumnExpr`：`COUNT(*), COUNT(CASE WHEN next_attempt_at <= ? THEN 1 END)`。PG 与 MySQL 共用一条语句，时间参数转 UTC。空表两项都返回 0；不得套用任务列表的 `WHERE` 或 `LIMIT`，否则会漏掉退避任务或超出批次的行。

## Test-only upsert 探针

| 位置 | 片段 | 方言 | 说明 |
|------|------|------|------|
| [`conformance/pgharness/upsert_test.go`](../backend/internal/repo/conformance/pgharness/upsert_test.go) | `CONFLICT (phone) DO UPDATE SET nickname = EXCLUDED.nickname` / `Returning("id, nickname")` | PG | 验证 bun `ON CONFLICT` 可用；不进入 `repo.UserRepo` 契约 |
| [`conformance/mysqlharness/upsert_test.go`](../backend/internal/repo/conformance/mysqlharness/upsert_test.go) | `DUPLICATE KEY UPDATE nickname = VALUES(nickname)` | MySQL | 验证 bun `ON DUPLICATE KEY` 可用；`VALUES()` 在 MySQL 8.0.20+ 已标记弃用但仍可用，接入生产 upsert 时再按目标版本决定是否换别名语法 |

## 错误归一

- no rows → `repo.ErrNotFound`（共享逻辑，[`bunstore/store.go`](../backend/internal/repo/bunstore/store.go) `wrapErr`）；
  唯一键冲突 → `repo.ErrAlreadyExists`，判定收口在 `dialect.uniqueViolation`（PG 实现在
  [`dialect_pg.go`](../backend/internal/repo/bunstore/dialect_pg.go) 判 `23505`），共享文件不再出现引擎条件。
- bun Audit Create 同样不包装错误（append-only 写，无 not-found 语义），不经过 `wrapErr`。
- bun Todos：`GetByIDAndUserID` 与 Create/Update 的回查经 `wrapErr`（no rows → `ErrNotFound`）；
  Delete 用 `RowsAffected == 0`；Count/List 错误不包装（无 not-found 语义，与 legacy 一致）。
- MySQL `1062` 的归一：`dialect_mysql.go` 的 `uniqueViolation` 判 `1062`，共享 `wrapErr` 不改。
- `repo.ErrLastAdmin` 由 `lockActiveAdminIDs` 之后的守卫逻辑产生，不是数据库错误码。
