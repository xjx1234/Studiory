# raw SQL 台账（bun users/OAuth/Audit/Todos + legacy Todos/Audit 对照）

- 状态：随 Step 2/3 维护；T1-4 起登记 legacy Todos/Audit（迁移对照），T2-0 起方言片段由 `dialect_*.go` 提供，T2-1/T2-2 起 bun 承载 Audit/Todos；T2-6/T2-7 删除 legacy 后收敛回 bunstore
- 相关：[ADR 0001](adr/0001-bun-step2-slice.md)、[ADR 0002](adr/0002-bun-step3-4-boundaries.md)、[多数据库支持方案](db-strategy-proposal.md)

## 口径

- **整段 SQL 逃逸**：`NewRaw` 或直接 `Exec` 完整 SQL。生产 `bunstore` 当前为 **0**。
  legacy 实现（sqlc 生成与手写 MySQL）本来就是整段 SQL，不在「逃逸」口径内；
  本文件只登记其查询与方言分支，作为 bun 迁移对照（T2-1/T2-2）。
- **SQL 片段**：传给 bun 查询构造器的 SQL 字符串（`Where`/`Set`/`Join`/`On`/`Order`/`For`/`Returning`/`Column`）。
  本文件逐条登记，不把方言片段静默计入 0。T2-0 起生产 bunstore 不再使用 `Returning`；
  `updatedAtExpr`/`likeOp`/`ciEqCond` 返回的片段与 `type:` tag 的 DML 编码由方言实现/审计，单列一节登记。
- 范围：生产 [`bunstore`](../backend/internal/repo/bunstore)（users + OAuth + Audit + Todos）、
  legacy PG（sqlc）/MySQL（手写）的 Todos 与 Audit（迁移对照）、test-only upsert 探针。
  legacy users/OAuth 不在此表：行为由 Users/OAuth conformance 固定，代码随 `pg`/sqlc 整体删除。
- `Set` 的动态参数由 `updateUser`/`updateUserOn` 的调用方提供，下表按**调用方**登记；
  `Set(set, args...)` 本身只是透传，不单独计行。

复核命令（定位 builder 片段；链式调用的一行可能包含多个片段，下表按片段拆开登记）：

```bash
grep -RnE '(\.|^[[:space:]]+)(Where|Set|Join|On|Order|For|Returning|Column)\(' \
  backend/internal/repo/bunstore \
  backend/internal/repo/conformance/pgharness/upsert_test.go \
  backend/internal/repo/mysql/bun_upsert_integration_test.go
```

legacy 整段 SQL 的复核命令（sqlc 查询文件 + 手写 MySQL）：

```bash
grep -RnE 'RETURNING|CURRENT_TIMESTAMP|now\(\)|::bigint|ORDER BY|LIMIT|OFFSET|before_value|after_value|jsonb|JSON' \
  backend/internal/repo/sqlc/query/todos.sql \
  backend/internal/repo/sqlc/query/admin_audit.sql \
  backend/internal/repo/mysql/store.go \
  backend/internal/repo/mysql/audit_repo.go
```

`before_value|after_value|jsonb|JSON` 用来覆盖 Audit 的 JSON 绑定方言点——没有这几个 token，
`admin_audit.sql` 与 `audit_repo.go` 在上述 pattern 下零命中。

方言实现提供的 SQL 片段（builder 命令搜不到，单独复核）：

```bash
grep -RnE 'CURRENT_TIMESTAMP|ILIKE|lower\(' backend/internal/repo/bunstore/dialect*.go
```

`mysql/store.go` 同一文件还含 legacy users/OAuth 片段（本表范围外，行为由 Users/OAuth
conformance 固定）；`todoRepo` 在文件末尾，按方法名定位。

`updateUser`/`updateUserOn` 的 `Set` 参数由调用方以字符串传入，grep 只命中透传点，
调用方片段（`UpdatePassword`/`UpdateProfile`/`UpdateRole`/`UpdateStatus`）需按下表人工核对。

## 生产片段：bunstore users/OAuth（PG/MySQL 通用）

| 位置 | 片段 | 说明 |
|------|------|------|
| `user_repo.go` `getUserByIDOn` | `id = ?` | 主键等值；Create/update 的统一回查也走它 |
| `user_repo.go` `GetByPhone` | `phone = ?` | 等值 |
| `user_repo.go` `UpdatePassword`（经 `updateUser`） | `password_hash = ?` | 等值赋值 |
| `user_repo.go` `UpdatePasswordIfUnchanged` | `password_hash = ?` / `updated_at = ...`（方言表达式） / `id = ?` / `password_hash = ?` | CAS 更新；`updated_at` 由 `dialect.updatedAtExpr()` 提供（见方言表） |
| `user_repo.go` `UpdateProfile`（经 `updateUserOn`） | `nickname = ?, avatar = ?` | 等值赋值 |
| `user_repo.go` `List` | `created_at DESC` | 排序 |
| `user_repo.go` `applyUserFilters` | `status = ?` | 等值过滤（List/Count 共用） |
| `user_repo.go` `UpdateRole`（经 `updateUserOn`） | `role = ?` | 等值赋值 |
| `user_repo.go` `UpdateStatus`（经 `updateUserOn`） | `status = ?` | 等值赋值 |
| `user_repo.go` `updateUserOn` | `updated_at = ...`（方言表达式） / `id = ?` | 统一写路径：Exec 后按 id 回查（ADR 0002 决策 3）；不拿 `RowsAffected` 判存在 |
| `user_repo.go` `lockActiveAdminIDs` | `role = ?` / `status = ?` / `Order("id")` / `For("UPDATE")` | LastAdmin 守卫；PG/MySQL 8 均支持 `FOR UPDATE`，锁顺序固定为 id，必须在事务内执行（`withAdminTx` 保证） |
| `oauth.go` `GetOAuth` | `provider = ?` / `open_id = ?` | 等值 |
| `oauth.go` `getOAuthByIDOn` | `id = ?` | `CreateOAuth` 的统一回查 |
| `oauth.go` `GetUserByOAuth` | `JOIN user_oauth AS o ON o.user_id = u.id` / `o.provider = ?` / `o.open_id = ?` | 显式 JOIN；表名/列名两引擎一致 |

## 生产片段：bunstore 方言相关（方言实现提供，MySQL 接入时必须处理）

片段来源列指向当前唯一的生产方言实现 `dialect_pg.go`；MySQL 方言（`dialect_mysql.go`）落地时
只需实现同一接口，共享 repo 文件不改。

| 位置 | 片段 | 来源 | MySQL 接入动作 |
|------|------|------|----------------|
| `user_repo.go` `GetByEmail` | `lower(email) = lower(?)` | `dialect_pg.go` `ciEqCond` | MySQL 覆盖方法返回 `email = ?` 即可：`email` 列是 ci 排序规则（见 [000005_identity_collation.up.sql](../backend/migrations/mysql/000005_identity_collation.up.sql)），不区分大小写且命中唯一索引；不要对列包函数 |
| `user_repo.go` `applyUserFilters` | `(phone ILIKE ? OR email ILIKE ? OR nickname ILIKE ?)` | `dialect_pg.go` `likeOp` | MySQL 覆盖方法返回 `LIKE`；`phone`/`email`/`nickname` 目前是 ci 排序规则，语义与 `ILIKE` 对齐。若将来改成 `_bin` 排序规则，需改为 `LOWER(col) LIKE LOWER(?)` 并说明索引代价 |
| `user_repo.go` `UpdatePasswordIfUnchanged` / `updateUserOn`、`todo_repo.go` `Update` | `CURRENT_TIMESTAMP` | `dialect_pg.go` `updatedAtExpr` | MySQL 覆盖方法返回 `CURRENT_TIMESTAMP(6)`，保住列定义的微秒精度 |
| 写入路径（`Create`/`CreateOAuth`/`updateUserOn`） | 无 `RETURNING` | — | T2-0 已按 ADR 0002 决策 3 统一为客户端 UUID + 显式列 + Exec 回查，MySQL 分支无需再改造写路径 |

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
`null`（JSON null，不是 SQL NULL）。MySQL 方言对 JSON 的内联格式化支持（`AppendJSON`）
与 `type:jsonb` 在 MySQL 模型上的行为留 T3-1 spike；验收要覆盖**转义正确性**——含单引号、
反斜杠、控制字符的 JSON 值各写一条，读回文本对齐 PG，`AppendJSON` 存在不等于转义正确
（MySQL 字面量反斜杠转义与 PG 的 `standard_conforming_strings` 机制不同）。

## 生产片段：bunstore Todos（T2-2 起）

| 位置 | 片段 | 说明 |
|------|------|------|
| `todo_repo.go` `CountByUserID` | `user_id = ?` | `COUNT(*)` 经 bun `Count`；去掉了 legacy PG 的 `::bigint`（`database/sql` 两引擎都扫描 int64）；无 not-found 语义，错误不包装 |
| `todo_repo.go` `ListByUserIDPaginated` | `user_id = ?` / `created_at DESC` / `LIMIT ? OFFSET ?` | 排序键仅 `created_at`（不加 id tiebreaker，与 legacy 契约一致）；空集返回空切片；错误不包装 |
| `todo_repo.go` `GetByIDAndUserID` | `id = ?` / `user_id = ?` / `LIMIT 1` | 经 `wrapErr` → `ErrNotFound` |
| `todo_repo.go` `Create` | 显式列 `id, user_id, title` | 客户端 UUID；`created_at`/`updated_at` 不进 INSERT（库默认）；Exec 后按 `id + user_id` 回查（带租户守卫，镜像 legacy MySQL） |
| `todo_repo.go` `Update` | `title = ?` / `done = ?` / `updated_at = ...`（方言表达式） / `id = ?` / `user_id = ?` | Exec 后回查；no-op 更新返回行，不用 `RowsAffected` 判存在 |
| `todo_repo.go` `Delete` | `id = ?` / `user_id = ?` | `RowsAffected == 0` → `ErrNotFound`（legacy PG 是 `RETURNING id`） |

写入后果（与 users 节同类，但重试语义不同）：CREATE 回查失败后调用方重试会生成新的
客户端 UUID → 产生重复行（todos 除主键外无业务唯一键，legacy MySQL 同语义），
不是 `ErrAlreadyExists`；UPDATE 回查失败重试幂等。

## Legacy Todos（迁移对照；bun 实现见上，两小节保留到 T2-6/T2-7 删除对应包）

PG 侧（sqlc）：查询在 [`todos.sql`](../backend/internal/repo/sqlc/query/todos.sql)，包装在
[`pg/todo_repo.go`](../backend/internal/repo/pg/todo_repo.go)，除 Count/List 外均经 `wrapErr`。

| 位置 | 片段 | 说明 |
|------|------|------|
| `todos.sql` `CountTodosByUserID` | `SELECT COUNT(*)::bigint ... WHERE user_id = $1` | `::bigint` 仅 PG；MySQL 用 `COUNT(*)`（扫描同为 int64） |
| `todos.sql` `ListTodosByUserIDPaginated` | `ORDER BY created_at DESC` / `LIMIT $2 OFFSET $3` | 两引擎同形（MySQL 用 `?` 占位）；排序与分页无方言差 |
| `todos.sql` `GetTodoByIDAndUserID` | `WHERE id = $1 AND user_id = $2 LIMIT 1` | 等值；两引擎同形 |
| `todos.sql` `CreateTodo` | `INSERT INTO todos (user_id, title) VALUES ($1, $2) RETURNING *` | `RETURNING` 仅 PG；`id`/`created_at`/`updated_at` 依赖库默认（`gen_random_uuid()`/`now()`）。ADR 0002 统一写路径：客户端 UUID + 显式列 + Exec 回查，时间戳不进 INSERT |
| `todos.sql` `UpdateTodo` | `SET title = $3, done = $4, updated_at = now()` / `RETURNING *` | `now()` 取 PG 事务开始时间；`RETURNING` 仅 PG → `updated_at` 改用方言表达式 + Exec 后回查。值未变化的 no-op 更新也返回行，不得用 `RowsAffected` 判存在（T3-1） |
| `todos.sql` `DeleteTodo` | `DELETE ... WHERE id = $1 AND user_id = $2 RETURNING id` | `RETURNING` 仅 PG；无行 → `pgx.ErrNoRows` → `wrapErr` → `ErrNotFound`；MySQL 用 `RowsAffected == 0` |

MySQL 侧（手写 [`mysql/store.go`](../backend/internal/repo/mysql/store.go) `todoRepo`）：

| 位置 | 片段 | 说明 |
|------|------|------|
| `todoRepo.CountByUserID` | `SELECT COUNT(*) FROM todos WHERE user_id=?` | 与 PG `::bigint` 对照 |
| `todoRepo.ListByUserIDPaginated` | `SELECT id, user_id, title, done, created_at, updated_at ... ORDER BY created_at DESC LIMIT ? OFFSET ?` | 同形；显式列而非 `SELECT *` |
| `todoRepo.GetByIDAndUserID` | `WHERE id=? AND user_id=? LIMIT 1` | `sql.ErrNoRows` → `wrapErr` → `ErrNotFound` |
| `todoRepo.Create` | `INSERT INTO todos (id, user_id, title) VALUES (?, ?, ?)` + `GetByIDAndUserID` 回查 | 客户端 UUID；`created_at`/`updated_at` 交给库默认（`DATETIME(6) DEFAULT CURRENT_TIMESTAMP(6)`） |
| `todoRepo.Update` | `UPDATE todos SET title=?, done=?, updated_at=CURRENT_TIMESTAMP(6) WHERE id=? AND user_id=?` + 回查 | `(6)` 保住列定义的微秒精度；不读 `RowsAffected`，回查无行走 `ErrNotFound` |
| `todoRepo.Delete` | `DELETE FROM todos WHERE id=? AND user_id=?`，`RowsAffected == 0` → `ErrNotFound` | 与 PG `RETURNING id` 对照 |

## Legacy Audit（迁移对照；bun 实现见上，两行保留到 T2-6/T2-7 删除对应包）

| 位置 | 片段 | 方言 | 说明 |
|------|------|------|------|
| [`sqlc/query/admin_audit.sql`](../backend/internal/repo/sqlc/query/admin_audit.sql) `CreateAdminAuditLog` | `INSERT INTO admin_audit_logs (operator_id, target_id, action, before_value, after_value) VALUES ($1, $2, $3, $4, $5)` | PG | `:exec`，无 `RETURNING`；`id`/`created_at` 依赖库默认（`gen_random_uuid()`/`now()`）；JSONB 参数以 `[]byte` 绑定，nil map 写 `null`；无 not-found 语义，错误不包装 |
| [`mysql/audit_repo.go`](../backend/internal/repo/mysql/audit_repo.go) `auditRepo.Create` | `INSERT INTO admin_audit_logs (id, operator_id, target_id, action, before_value, after_value) VALUES (?, ?, ?, ?, ?, ?)` | MySQL | 客户端 UUID；`created_at` 库默认；JSON 以文本写入；错误直接返回（不走 `wrapErr`） |

## Legacy 方言差异汇总（bun 迁移动作）

| 差异点 | PG legacy | MySQL legacy | bun 迁移动作（ADR 0002 决策 3） |
|--------|-----------|--------------|--------------------------------|
| 主键生成 | `id DEFAULT gen_random_uuid()`，INSERT 不写 id | `id CHAR(36)` 无默认，客户端 `uuid.New()` | 两引擎统一客户端 UUID + 显式列 |
| INSERT 回读 | `RETURNING *` | Exec + 按 id 回查 | Exec + 回查，不用 `RETURNING` |
| `updated_at` | `now()`（事务开始时间） | `CURRENT_TIMESTAMP(6)`（语句时间） | 方言表达式收敛到 `dialect_*` |
| 删除判不存在 | `RETURNING id` → `pgx.ErrNoRows` | `RowsAffected == 0` | 按 ADR 0002：CAS/DELETE 用 `RowsAffected` |
| 更新判不存在 | `RETURNING *` → `ErrNoRows` | Exec + 回查 → `sql.ErrNoRows` | Exec + 回查；no-op 更新不判 not found |
| JSON 参数 | JSONB，`[]byte` 直接绑定 | JSON 文本 `string(before)` | PG 已定：`type:jsonb` + `json.RawMessage`（tag 参与 DML 编码，见 Audit 节）；MySQL 的 `AppendJSON` 支持与 tag 行为由 T3-1 验证 |
| COUNT | `COUNT(*)::bigint` | `COUNT(*)` | 去掉 PG cast |

## Test-only upsert 探针

| 位置 | 片段 | 方言 | 说明 |
|------|------|------|------|
| [`conformance/pgharness/upsert_test.go`](../backend/internal/repo/conformance/pgharness/upsert_test.go) | `CONFLICT (phone) DO UPDATE SET nickname = EXCLUDED.nickname` / `Returning("id, nickname")` | PG | 验证 bun `ON CONFLICT` 可用；不进入 `repo.UserRepo` 契约 |
| [`mysql/bun_upsert_integration_test.go`](../backend/internal/repo/mysql/bun_upsert_integration_test.go) | `DUPLICATE KEY UPDATE nickname = VALUES(nickname)` | MySQL | 验证 bun `ON DUPLICATE KEY` 可用；`VALUES()` 在 MySQL 8.0.20+ 已标记弃用但仍可用，接入生产 upsert 时再按目标版本决定是否换别名语法 |

## 错误归一

- no rows → `repo.ErrNotFound`（共享逻辑，[`bunstore/store.go`](../backend/internal/repo/bunstore/store.go) `wrapErr`）；
  唯一键冲突 → `repo.ErrAlreadyExists`，判定收口在 `dialect.uniqueViolation`（PG 实现在
  [`dialect_pg.go`](../backend/internal/repo/bunstore/dialect_pg.go) 判 `23505`），共享文件不再出现引擎条件。
- legacy PG：[`pg/user_repo.go`](../backend/internal/repo/pg/user_repo.go) `wrapErr` 把 `pgx.ErrNoRows` → `ErrNotFound`、`23505` → `ErrAlreadyExists`；Todos 的 Get/Create/Update/Delete 均经它，Count/List 空集不产生 `ErrNotFound`。
- legacy MySQL：[`mysql/store.go`](../backend/internal/repo/mysql/store.go) `wrapErr` 把 `sql.ErrNoRows` → `ErrNotFound`、`1062` → `ErrAlreadyExists`；Todos Delete 例外——`RowsAffected == 0` 直接返回 `ErrNotFound`；Count 直接返回驱动错误，List 仅行扫描经 `scanTodo` → `wrapErr`（`rows.Err()` 原样返回），空集不产生 `ErrNotFound`；Audit Create 两引擎都不包装。
- bun Audit Create 同样不包装错误（append-only 写，无 not-found 语义），不经过 `wrapErr`。
- bun Todos：`GetByIDAndUserID` 与 Create/Update 的回查经 `wrapErr`（no rows → `ErrNotFound`）；
  Delete 用 `RowsAffected == 0`；Count/List 错误不包装（无 not-found 语义，与 legacy 一致）。
- MySQL `1062` 的归一：bun 侧只需在 `dialect_mysql.go` 的 `uniqueViolation` 判 `1062`，共享 `wrapErr` 不改；legacy MySQL 行为不变。
- `repo.ErrLastAdmin` 由 `lockActiveAdminIDs` 之后的守卫逻辑产生，不是数据库错误码。
