# Step 2 raw SQL 台账（bun users/OAuth）

- 状态：随 Step 2 维护
- 相关：[ADR 0001](adr/0001-bun-step2-slice.md)、[多数据库支持方案](db-strategy-proposal.md)

## 口径

- **整段 SQL 逃逸**：`NewRaw` 或直接 `Exec` 完整 SQL。生产 `bunstore` 当前为 **0**。
- **SQL 片段**：传给 bun 查询构造器的 SQL 字符串（`Where`/`Set`/`Join`/`On`/`Order`/`For`/`Returning`）。
  本文件逐条登记，不把方言片段静默计入 0。
- 范围：生产 [`bunstore`](../backend/internal/repo/bunstore)（users + OAuth）与 test-only upsert 探针。
  legacy `pg`/`mysql`/`sqlc` 不在本表；它们随 Step 3/4 迁移时另行审计。
- `Set` 的动态参数由 `updateUser`/`updateUserOn` 的调用方提供，下表按**调用方**登记；
  `Set(set, args...)` 本身只是透传，不单独计行。

复核命令（定位 builder 片段；链式调用的一行可能包含多个片段，下表按片段拆开登记）：

```bash
grep -RnE '(\.|^[[:space:]]+)(Where|Set|Join|On|Order|For|Returning)\(' \
  backend/internal/repo/bunstore \
  backend/internal/repo/pg/bun_upsert_integration_test.go \
  backend/internal/repo/mysql/bun_upsert_integration_test.go
```

`updateUser`/`updateUserOn` 的 `Set` 参数由调用方以字符串传入，grep 只命中透传点，
调用方片段（`UpdatePassword`/`UpdateProfile`/`UpdateRole`/`UpdateStatus`）需按下表人工核对。

## 生产片段：PG/MySQL 通用

| 位置 | 片段 | 说明 |
|------|------|------|
| `user_repo.go` `getUserByIDOn` | `id = ?` | 主键等值 |
| `user_repo.go` `GetByPhone` | `phone = ?` | 等值 |
| `user_repo.go` `UpdatePassword`（经 `updateUser`） | `password_hash = ?` | 等值赋值 |
| `user_repo.go` `UpdatePasswordIfUnchanged` | `password_hash = ?` / `updated_at = CURRENT_TIMESTAMP` / `id = ?` / `password_hash = ?` | CAS 更新；`CURRENT_TIMESTAMP` 在 MySQL 需写成 `CURRENT_TIMESTAMP(6)` 才能保住列定义的微秒精度 |
| `user_repo.go` `UpdateProfile`（经 `updateUserOn`） | `nickname = ?, avatar = ?` | 等值赋值 |
| `user_repo.go` `List` | `created_at DESC` | 排序 |
| `user_repo.go` `applyUserFilters` | `status = ?` | 等值过滤（List/Count 共用） |
| `user_repo.go` `UpdateRole`（经 `updateUserOn`） | `role = ?` | 等值赋值 |
| `user_repo.go` `UpdateStatus`（经 `updateUserOn`） | `status = ?` | 等值赋值 |
| `user_repo.go` `updateUserOn` | `updated_at = CURRENT_TIMESTAMP` / `id = ?` | 同上，MySQL 接分支时用 `CURRENT_TIMESTAMP(6)` |
| `user_repo.go` `lockActiveAdminIDs` | `role = ?` / `status = ?` / `Order("id")` / `For("UPDATE")` | LastAdmin 守卫；PG/MySQL 8 均支持 `FOR UPDATE`，锁顺序固定为 id，必须在事务内执行（`withAdminTx` 保证） |
| `oauth.go` `GetOAuth` | `provider = ?` / `open_id = ?` | 等值 |
| `oauth.go` `GetUserByOAuth` | `JOIN user_oauth AS o ON o.user_id = u.id` / `o.provider = ?` / `o.open_id = ?` | 显式 JOIN；表名/列名两引擎一致 |

## 生产片段：方言相关（MySQL 接入时必须处理）

| 位置 | 片段 | 方言 | MySQL 接入动作 |
|------|------|------|----------------|
| `user_repo.go` `GetByEmail` | `lower(email) = lower(?)` | PG 表达式 | MySQL 的 `email` 列是 ci 排序规则（见 [000005_identity_collation.up.sql](../backend/migrations/mysql/000005_identity_collation.up.sql)），改用 `email = ?` 即可保持不区分大小写并命中唯一索引；不要对列包函数 |
| `user_repo.go` `applyUserFilters` | `(phone ILIKE ? OR email ILIKE ? OR nickname ILIKE ?)` | `ILIKE` 仅 PG | MySQL 用 `LIKE`；`phone`/`email`/`nickname` 目前是 ci 排序规则，语义与 `ILIKE` 对齐。若将来改成 `_bin` 排序规则，需改为 `LOWER(col) LIKE LOWER(?)` 并说明索引代价 |
| `user_repo.go` `Create` | `Returning("*")` | `RETURNING` 仅 PG | MySQL 需在 Go 侧生成 UUID（MySQL `users.id` 无默认值），insert 后按 id 回查；或改为 `uuid()` 默认值 + 回查 |
| `user_repo.go` `updateUserOn` | `Returning("*")` | `RETURNING` 仅 PG | MySQL 改为先 `UPDATE` 看 `RowsAffected`，再按 id 回查；现有 `sql.ErrNoRows` → 回查分支可复用 |
| `oauth.go` `CreateOAuth` | `Returning("*")` | `RETURNING` 仅 PG | 同 `users`：MySQL 需在 Go 侧生成 UUID 后回查 |

## Test-only upsert 探针

| 位置 | 片段 | 方言 | 说明 |
|------|------|------|------|
| [`pg/bun_upsert_integration_test.go`](../backend/internal/repo/pg/bun_upsert_integration_test.go) | `CONFLICT (phone) DO UPDATE SET nickname = EXCLUDED.nickname` / `Returning("id, nickname")` | PG | 验证 bun `ON CONFLICT` 可用；不进入 `repo.UserRepo` 契约 |
| [`mysql/bun_upsert_integration_test.go`](../backend/internal/repo/mysql/bun_upsert_integration_test.go) | `DUPLICATE KEY UPDATE nickname = VALUES(nickname)` | MySQL | 验证 bun `ON DUPLICATE KEY` 可用；`VALUES()` 在 MySQL 8.0.20+ 已标记弃用但仍可用，接入生产 upsert 时再按目标版本决定是否换别名语法 |

## 错误归一

- no rows → `repo.ErrNotFound`；PG `23505` → `repo.ErrAlreadyExists`（[`bunstore/store.go`](../backend/internal/repo/bunstore/store.go) `wrapErr`）。
- MySQL `1062` 的归一仍由 legacy MySQL 实现覆盖；bun 的 MySQL 分支落地时需同步扩展 `wrapErr`，并纳入同一套 conformance。
- `repo.ErrLastAdmin` 由 `lockActiveAdminIDs` 之后的守卫逻辑产生，不是数据库错误码。
