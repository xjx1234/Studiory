# 示例模块：Todo（待办）

脚手架内置的**完整竖切示例**，演示从表结构到 API 的标准路径。真实项目可复制后改名，或删除示例（见文末）。

## 涉及文件

| 步骤 | 路径 |
|------|------|
| 迁移 | `backend/migrations/000002_example_todos.up.sql` |
| Repo 接口 | `backend/internal/repo/todo_repo.go` |
| Repo 实现 | `backend/internal/repo/bunstore/todo_repo.go`（bun 查询构建器，PG/MySQL 同一实现，方言差异经 `dialect_*.go`） |
| 业务 | `backend/internal/service/todo/service.go` |
| HTTP | `backend/internal/http/user_todo.go` |
| 装配 | `internal/app/app.go`、`internal/http/module.go`（`TodoModule`） |

> `000002_*.up.sql` 首行注释里的「migration → sqlc → repo」是历史产物（sqlc 已删除）；迁移文件不可原地修改，实际数据访问以本页 Repo 实现行为准。

## API（需登录）

请求头：`Authorization: Bearer <access_token>`

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/api/v1/user/todos?page=&page_size=` | 页码列表，支持跳页，带总数 |
| GET | `/api/v1/user/todos/cursor?limit=20` | 游标列表，按顺序续读，不查总数 |
| POST | `/api/v1/user/todos` | 创建 |
| GET | `/api/v1/user/todos/:id` | 详情 |
| PATCH | `/api/v1/user/todos/:id` | 更新 |
| DELETE | `/api/v1/user/todos/:id` | 删除 |

### 页码分页

适用于需要总数或跳页的列表。深翻页仍有 OFFSET 成本，数据变化时可能重复或遗漏。

- `page`：从 1 开始（默认 1；上限 10000，超出按 10000 处理）
- `page_size`：1~100（默认 20）
- 返回结构在统一响应 `data` 字段内，包含：`items`、`page`、`page_size`、`total`

示例：

```json
{
  "data": {
    "items": [/* TodoItem[] */],
    "page": 1,
    "page_size": 20,
    "total": 1
  }
}
```

### 游标分页

首次请求省略 `cursor`，从响应的 `data.next_cursor` 取出续页令牌。返回空字符串时停止，不要再用空游标发起请求，否则会从第一页重新开始。

```http
GET /api/v1/user/todos/cursor?limit=20
GET /api/v1/user/todos/cursor?limit=50&cursor=<上次返回的非空 next_cursor>
```

- `limit` 默认 20，范围 1～100，翻页时可以改变。非法值、重复的 `limit` 或 `cursor`、混入 `page` / `page_size`，以及无效或不匹配的游标均返回 HTTP 400。后台 `/api/v1/admin/users/cursor` 仍用 `page_size`。
- `data` 只有 `items` 和 `next_cursor`。空列表为 `{"items":[],"next_cursor":""}`。每次只查 `limit + 1` 行，用多出的一行判断是否还有下一页；游标来自最后一条**实际返回**的记录。
- 按 `created_at DESC, id DESC` 严格续读，即使时间相同或边界行被删除，也无需重新定位该行。时间使用数据库的 UTC 微秒精度，不能从展示时间重建。该接口不提供快照：排在已读边界之前的新记录需重新从首页读取。
- 游标绑定当前用户和模块，摘要只用于发现误用，不是授权凭据。仓储始终以登录用户的 `user_id` 限定范围。新增业务筛选条件时，请同步将规范化的筛选值纳入游标范围。

升级时先应用 PostgreSQL `000011` 或 MySQL `000008`，将原有两列索引替换为 `idx_todos_cursor(user_id, created_at DESC, id DESC)`。新索引同时支持页码列表。大表请预留建索引的时间、磁盘和锁等待预算。

### 创建

```json
POST /api/v1/user/todos
{ "title": "学完第一章" }
```

### 更新

PATCH 是部分更新：只传需要修改的字段，未出现的字段保持原值；两个字段都省略返回参数校验错误。

```json
PATCH /api/v1/user/todos/{id}
{ "done": true }
```

```json
PATCH /api/v1/user/todos/{id}
{ "title": "学完第一章", "done": true }
```

## 本地验证流程

```bash
# 1. 迁移（把库迁到 HEAD；MySQL 用 make migrate-up DB_DRIVER=mysql）
make migrate-up

# 2. 启动
cd backend && go run .

# 3. 注册并登录（开发验证码 123456）
curl -s -X POST http://localhost:8080/api/v1/auth/register \
  -H 'Content-Type: application/json' \
  -d '{"grant_type":"code","code_type":"sms","phone":"13800138000","code":"123456"}'

# 4. 用返回的 access_token 创建待办
curl -s -X POST http://localhost:8080/api/v1/user/todos \
  -H "Authorization: Bearer <token>" \
  -H 'Content-Type: application/json' \
  -d '{"title":"示例待办"}'
```

## 如何删除示例

> 本项目已决定保留并迁移本示例（[迁移记录](../archive/db-migration-todos.md) T0-3）；以下步骤仅适用于复制脚手架的下游项目。

`make new-module` 不再依赖 Todo。下游可以只移除示例 API 和代码，保留数据表与历史 SQL，之后仍可继续生成模块。不要删除[生成标记](../architecture.md#新增业务模块标准步骤)，也不要删除或重写任何已发布迁移。`todo` 仍为保留名。

1. 移除 `app/app.go` 的 Todo 构造和注册、`http/module.go` 的 `TodoModule`，再移除 `http/user_todo.go`、`service/todo`、`repo/todo_repo.go`、`repo/bunstore/todo_repo.go` 和 `repo/bunstore/todo_repo_test.go`。清理相关 import、`Storage.Todos`、仓储访问器、模型及 `constraints_test.go` 的冻结清单。
2. 清理 HTTP 的 fake、router、PATCH 用例，以及 `docs/api/openapi.yaml` 的 Todo schema、路径和 `openapi_schema_test.go` 的对应断言。移除 `repo/conformance/todos.go`、`RunTodos` 定义及两套调用、测试清表语句和 `e2e/api_test.go` 的 `TestTodoLifecycle`。保留两个 harness 的 `// scaffold:conformance`，以及生成模块共用的 `repo/bunstore/owned_list_test.go`、`e2e/owned_cursor_test.go` 和 `cursorQuerySpecs`。
3. 如使用性能基线，替换 `scripts/perf-baseline.sh` 和 `tests/performance/baseline.js` 的 Todo 场景。若还要删除表，确认数据处置方案后分别**新增**两种数据库的迁移，同步声明式 schema 及 `dbparity` 的表与级联删除断言；只移除 API 时无需改表。
4. **先验证空项目**：在生成任何模块前运行 `make lint`、`make test`、`make openapi-check` 和 `make docs-check`。`router_test.go` 中若不再使用 `pagination`，移除它的 import；`user_patch_test.go` 要保留资料测试，并清理不再使用的 `encoding/json`。不要删除通用的 `CheckOwnedListSQL`、`CheckOwnedCursor`，也不要删除后台游标仍在使用的 `cursorQuerySpecs`。
5. **再验证扩展**：在临时副本依次运行 `make new-module NAME=order` 和 `make new-module NAME=invoice`，复跑上述检查与 `make cover`。按所选数据库迁移到最新版本后，验证 `/ready`、两种分页及 CRUD；原 `/api/v1/user/todos` 应返回 404。

## 复制成真实业务模块

直接运行脚手架，不要在 Todo 目录上改名：

```bash
make new-module NAME=<name>
```

脚本会同时生成页码与游标接口（例如 `/api/v1/user/orders` 和 `/api/v1/user/orders/cursor`），并按分层约定自动接线：两引擎迁移 + 声明式 schema、repo 接口与 `bunstore` 实现、service 与单测、handler 与 `Module`、OpenAPI 契约与 schema 测试、conformance 套件与 E2E happy path，并在最后运行 `gofmt` / `go build` / 目标包测试 / integration tag `go vet` 自检。生成后按领域调整表结构与字段，再同步 OpenAPI、测试与声明（详见 [architecture.md](../architecture.md) 的「新增业务模块」与 [backend/schema/README.md](../../backend/schema/README.md)）。

Todo 模块保留为已提交历史迁移的参考实现；迁移文件不可原地修改。
