# 示例模块：Admin 用户管理

演示如何在 **RBAC + admin 路由** 下编写后台管理类接口：用户列表分页、查看详情、修改角色、启用 / 禁用账号。禁用账号会**即时吊销其登录态**（access token 立即失效，且无法用 refresh token 续期）。

## 涉及文件

| 步骤 | 路径 |
|------|------|
| 迁移 | `backend/migrations/000003_user_status.up.sql`（`users.status` + 创建时间索引） |
| Repo 接口 | `backend/internal/repo/user_repo.go`（`List` / `Count` / `UpdateRole` / `UpdateStatus`） |
| Repo 实现 | `backend/internal/repo/bunstore/user_repo.go`（bun 查询构建器，PG/MySQL 同一实现，方言差异经 `dialect_*.go`） |
| 业务 | `backend/internal/service/admin/service.go` |
| HTTP | `backend/internal/http/admin.go` |
| 鉴权联动 | `backend/internal/service/auth/service.go`（`issueResult` / `Refresh` 禁用校验） |
| 装配 | `internal/app/app.go`、`internal/http/module.go`（`AdminModule`） |

## API（需 admin 角色）

请求头：`Authorization: Bearer <access_token>`，且 token 内角色与数据库中的角色都必须为 `admin`
（以 DB 为准，见「安全约束」）。非 admin 访问返回 `403 err_forbidden`。

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/api/v1/admin/users?page=&page_size=&keyword=&status=` | 用户列表（分页 + 过滤） |
| GET | `/api/v1/admin/users/cursor?cursor=&page_size=&keyword=&status=` | 顺序翻页或分批导出（不计算总数） |
| GET | `/api/v1/admin/users/:id` | 用户详情 |
| PATCH | `/api/v1/admin/users/:id/role` | 修改角色 |
| PATCH | `/api/v1/admin/users/:id/status` | 启用 / 禁用 |

### 列表过滤参数

- `keyword`：对 `phone` / `email` / `nickname` 做前后通配模糊匹配（PG `ILIKE`，MySQL 在 ci 排序规则下等价 `LIKE`），为空不过滤。输入中的 `\`、`%`、`_` 会先转义再拼接（SQL 带显式 `ESCAPE`），因此按字面匹配，不能拿 `%` 当通配符用
- `status`：`active` / `disabled`，为空不过滤（传非法值返回 `400`）
- `page` / `page_size`：同统一分页约定（`page` 从 1 开始、上限 10000，`page_size` 1~100；超出上限按上限处理）

返回结构（统一响应 `data` 字段内）：

```json
{
  "data": {
    "items": [
      {
        "id": "uuid",
        "phone": "13800138000",
        "email": "",
        "nickname": "用户8000",
        "avatar": "",
        "role": "user",
        "status": "active",
        "created_at": "2026-06-23T11:00:00+08:00",
        "updated_at": "2026-06-23T11:00:00+08:00"
      }
    ],
    "page": 1,
    "page_size": 20,
    "total": 1
  }
}
```

### 游标分页与分批导出

需要跳页或总数时继续用 `GET /api/v1/admin/users`。连续遍历或分批导出用 `GET /api/v1/admin/users/cursor`，同样需要管理员权限并受用户级限流。新接口返回 `data.items`、`data.next_cursor`，没有 `page` 和 `total`。服务端多读一条判断是否还有下一批，不执行 `COUNT(*)` 或深 `OFFSET`。

- 首次省略 `cursor`，每次将 `next_cursor` 原样传回；空串表示结束，包括最后一页恰好满页的情况。`page_size` 默认 20、最大 100，可在翻页时调整。
- `keyword`、`status` 规则与原接口相同，后续请求必须保持不变。换筛选条件时从第一页重新开始。无效游标、筛选条件不匹配、非法状态或传入 `page` 返回 HTTP 400（业务码 20001）。
- 游标是位置而非授权凭据。它保留 UTC 微秒时间与 ID，并包含版本和筛选条件摘要；不依赖上一条记录仍然存在。不要用响应中秒级的 `created_at` 自行拼接游标。

示例：用 Bash 和 jq 按批读取活跃用户的 ID，`ADMIN_TOKEN` 为当前管理员的访问令牌：

```bash
set -euo pipefail
cursor=''
while :; do
  result=$(curl -fsSG 'http://localhost:8080/api/v1/admin/users/cursor' \
    -H "Authorization: Bearer $ADMIN_TOKEN" \
    --data-urlencode 'status=active' --data-urlencode 'page_size=100' \
    --data-urlencode "cursor=$cursor")
  jq -r '.data.items[].id' <<< "$result"
  cursor=$(jq -er '.data.next_cursor' <<< "$result")
  [[ -n $cursor ]] || break
done
```

### 规模边界与增长路径

- 两个接口按 `created_at DESC, id DESC` 排序。游标从上一批最后返回的键**严格向后**查。新增的更晚记录不会挤动已读边界，但这不是跨请求快照；删除、回填或状态变化仍会影响结果。需要固定时点的完整报表时，应单独建立快照导出任务。
- PostgreSQL `000010`、MySQL `000007` 新增 `idx_users_cursor(created_at DESC, id DESC)`。部署前先执行迁移；大表建索引要预留时间、磁盘和锁等待预算。页码接口依然使用 OFFSET + COUNT。
- 游标消除跳过前面记录的开销，不会把 `%keyword%` 变成索引等值查询。筛选选择性很低时仍可能扫描大量记录，请在业务数据量上检查执行计划。按需考虑前缀搜索、PG `pg_trgm` 或 MySQL `FULLTEXT`。

### 修改角色

```json
PATCH /api/v1/admin/users/{id}/role
{ "role": "admin" }   // 仅允许 admin / user
```

### 启用 / 禁用

```json
PATCH /api/v1/admin/users/{id}/status
{ "status": "disabled" }   // 仅允许 active / disabled
```

## 安全约束

- **不能操作自己**：管理员不能修改自己的角色，也不能禁用自己（返回 `10012 err_cannot_modify_self`），避免把自己锁在系统外或失去管理入口。
- **禁用即时生效**：`status=disabled` 时吊销该用户在变更时刻之前创建的全部会话，并写入 `<prefix>:revoke:uid:<id>` 吊销键（值=变更时刻，TTL=access token 有效期），
  `Auth` 中间件的 `session.Store.CheckAccess` 会立即拦截其现有 access token。
- **吊销失败会补偿**：改角色/禁用先在业务事务内登记 `pending_session_revocations`，提交后立即吊销；
  失败时响应 `sessions_revoked=false`，由 `internal/revocation.Compensator` 持续重试，
  进程重启不丢（[ADR 0006](../adr/0006-session-revocation-outbox.md)）。
- **`/admin` 以数据库角色为准**：每次请求回查 DB 的 `role`/`status`（`middleware.RequireRoleDB`），
  被降权用户的旧令牌即使还没被吊销也会被拒绝（[ADR 0006](../adr/0006-session-revocation-outbox.md)）。
- **禁用后无法续期**：`auth.Refresh` 会重新加载用户，若已禁用则拒绝换发新 token（`10011 err_account_disabled`）；登录入口 `issueResult` 同样拒绝禁用账号。
- **审计与变更同事务（fail-closed）**：改角色/禁用与 `admin_audit_logs` 写入在同一事务内完成
  （[ADR 0003](../adr/0003-n8-audit-same-tx.md)），审计写失败则变更整体回滚、接口返回 500，
  不存在「变更已生效但无审计记录」的状态；失败原因计入 `admin_audit_write_failed_total{reason}` 指标
  （见 [metrics.md](../metrics.md)）。审计的 before/after 来自事务内锁定读，不会读到过期的旧值。

## 本地验证流程

```bash
# 1. 迁移到最新版本
migrate -path backend/migrations -database "$DATABASE_URL" up

# 2. 初始化一个 admin（见 cmd/seed）
cd backend && go run ./cmd/seed -phone 13900000000 -password 'Admin@123456'

# 3. 以 admin 登录拿到 access_token，再列出用户
curl -s "http://localhost:8080/api/v1/admin/users?page=1&page_size=20" \
  -H "Authorization: Bearer <admin_token>"

# 4. 禁用某用户（其在线会话立即失效）
curl -s -X PATCH "http://localhost:8080/api/v1/admin/users/<uid>/status" \
  -H "Authorization: Bearer <admin_token>" \
  -H 'Content-Type: application/json' \
  -d '{"status":"disabled"}'
```

详细分层说明见 [architecture.md](../architecture.md)。
