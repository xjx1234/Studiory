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
| GET | `/api/v1/user/todos?page=&page_size=` | 列表（当前用户，分页） |
| POST | `/api/v1/user/todos` | 创建 |
| GET | `/api/v1/user/todos/:id` | 详情 |
| PATCH | `/api/v1/user/todos/:id` | 更新 |
| DELETE | `/api/v1/user/todos/:id` | 删除 |

分页约定：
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
>
> **注意**：当前 `make new-module` 脚手架依赖 Todo 示例与历史迁移作为模板与接线锚点，删除后将无法再直接运行 `make new-module`（见 [final-03-review.md](../final-03-review.md) F03-06）。若后续仍计划用脚手架生成新模块，请先完成全部 `make new-module` 生成或保留 Todo 示例，再决定是否下线示例接口。

若不需要 Todo 演示：

1. 在只应用到早期版本的全新库上按版本回滚（已有后续迁移时不要直接 `migrate down 1`，改用手写补偿迁移删表；`000002_*` 属于已发布历史迁移，复用 `Migrations` 不可变闸门时保留迁移文件本身，改用新增删表迁移）
2. 删除上表所列 Todo 相关源码、`000002_*` 迁移与对应声明式 schema 条目
3. 清理 `internal/app/app.go` 中的 Todo 注入、`internal/http/module.go` 的 `TodoModule`、HTTP 测试 fake/router 装配、conformance 入口/两套 harness、E2E 用例，以及 `docs/api/openapi.yaml` 中的 Todo 路径与 schema（`openapi_schema_test.go` 的 schemaCase 也要同步删）

## 复制成真实业务模块

直接运行脚手架，不要在 Todo 目录上改名：

```bash
make new-module NAME=<name>
```

脚本会按分层约定生成同样的竖切片并自动接线：两引擎迁移 + 声明式 schema、repo 接口与 `bunstore` 实现、service 与单测、handler 与 `Module`、OpenAPI 契约与 schema 测试、conformance 套件与 E2E happy path，并在最后运行 `gofmt` / `go build` / 目标包测试 / integration tag `go vet` 自检。生成后按领域调整表结构与字段，再同步 OpenAPI、测试与声明（详见 [architecture.md](../architecture.md) 的「新增业务模块」与 [backend/schema/README.md](../../backend/schema/README.md)）。

Todo 模块保留为已提交历史迁移的参考实现；迁移文件不可原地修改。
