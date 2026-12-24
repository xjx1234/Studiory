# FINAL-03：Go API 脚手架发布前质量复核

**最终评分：94/100（初评 86，提升 8 分）。建议进入 FINAL-04，准备发布 `v1.0.0`。**

2026-12-23 从 `bf204bb` 初评到 `d997f51` 复核。原 2 个 P1、4 个 P2、2 个 P3 均达到约定验收条件。本轮未发现新的发布阻塞项。本报告评估可复用脚手架，不是生产容量、可用性或合规认证，也不代表版本已经发布。

> **复核后的发布准备**：评分固定在 `d997f51`。后续改动已加入 ShellCheck 和 actionlint 两个 CI 任务、[后台游标分页](examples/admin-user-management.md#游标分页与分批导出)与[独立装配标记](architecture.md#新增业务模块标准步骤)。发布时需对新的提交重新核对 CI、Migrations 和 Acceptance，不应直接沿用下表中的历史运行结果。

## 同口径评分

仍按六个维度直接相加。分数是工程判断，不从覆盖率或 CI 通过率换算；不因明确排除的 Dependabot、Grafana 看板和告警模板扣分。

| 维度 | 满分 | 初评 | 复核 | 依据和保留分 |
|---|---:|---:|---:|---|
| 架构与维护 | 15 | 14 | 14 | 模块边界、仓储契约和导入约束明确。配置与生成逻辑仍集中；生成器解耦的收益计入开发体验。 |
| 功能与数据一致性 | 20 | 16 | 19 | PATCH 消除跨字段覆盖；并列时间排序稳定。OFFSET 不提供跨请求的一致性快照。 |
| 故障恢复与生命周期 | 20 | 16 | 19 | 慢 Redis、长请求排空及失败退出均验证通过。自定义超时时仍需手动协调容器宽限期。 |
| 测试与交付 | 20 | 18 | 19 | 多版本迁移保护、双库回归、部署和新项目验收通过。全量 ShellCheck 和 actionlint 本次本机通过，尚非每次提交的 CI 必检项。 |
| 新项目开发体验 | 15 | 13 | 14 | 改名后可移除 Todo 并连续生成模块。生成器仍使用 Admin、Audit 的部分文本锚点；无 Todo 的完整组合场景不是独立 CI 步骤。 |
| 文档与可观测性 | 10 | 9 | 9 | 积压指标语义已纠正，能识别过期快照。保留 1 分反映删除示例和旧版升级仍需手动同步多个文件，并非积压统计未通过。 |
| **合计** | **100** | **86** | **94** | **原 8 项全部通过，两项发布阻塞解除。** |

## 八项验收结果

下表中“批次实测”为修复时在隔离环境的记录；“本轮”指对 `d997f51` 重新执行的检查。不能将批次测量值理解为本轮的实时性能数据。

| 编号 | 结论 | 验收证据 |
|---|---|---|
| F03-01 · P1 并发 PATCH | 通过 · `64fc3e1` | [服务](../backend/internal/service/user/service.go)不再预读拼接，[仓储](../backend/internal/repo/bunstore/user_repo.go)只写非 nil 列。批次实测两个 HTTP 200 后昵称、头像均持久化；[双库回归](../backend/internal/repo/conformance/users.go)使用行锁同步并验证最终值，含清空与不存在用户。 |
| F03-02 · P1 迁移保护 | 通过 · `e170701` | [脚本](../scripts/check_migrations_immutable.sh)核对每个可达标签和传入的事件基准；旧库升级另取最早可达快照。本轮重跑[合成历史测试](../scripts/test_migrations_immutable.sh)，3 版 × 2 方言 × 2 方向 × 3 种变更共 36 种修改、删除、重命名均被拒，新增版本可通过。 |
| F03-03 · P2 分页 | 通过 · `64fc3e1` | 用户、[Todo](https://github.com/xjx1234/Studiory/blob/d997f511babdb44b706afef6f3134766d57d6765/backend/internal/repo/bunstore/todo_repo.go)及[模板](../scripts/new_module.py)统一按 `created_at DESC, id DESC` 排序。批次 PG 实测前 420 条由 408 个不同 ID 提升到 420 个；全部 56 页的 1,112 条记录顺序正确、无重复。双引擎覆盖同刻跨页。 |
| F03-04 · P2 就绪探针 | 通过 · `aaa152b` | [Redis 客户端](../backend/internal/store/redis.go)传递 I/O 和 TLS 拨号截止时间。批次实测 Redis 暂停两次，`/ready` 均约 2.002s 返回 503（原 3.003s），`/health` 为 200，恢复后就绪。当前 CI 包含[静默 Redis 回归](../backend/internal/app/app_integration_test.go)。 |
| F03-05 · P2 优雅停机 | 通过 · `aaa152b` | [入口](../backend/main.go)与[关闭逻辑](../backend/internal/app/app.go)区分成功与失败。批次回环 SMTP 延迟 11s 后请求成功、进程退出 0；刻意超时后退出 1 且无安全退出日志。当前 CI 覆盖[登录及长发码请求](../backend/e2e/shutdown_test.go)。 |
| F03-06 · P2 模块解耦 | 通过 · `fd2e4ad`、`d997f51` | [生成器](../scripts/new_module.py)改用独立标记，[改名工具](../scripts/rename-imports.go)只改 import。本轮在干净副本先改名，再移除 Todo 代码、测试装配与契约，连续生成 `order` 和 `invoice`；编译、全量单测、OpenAPI 和带 integration 标签的 vet 通过。30 个原 SQL 逐文件未变，新增 8 个 SQL 只在副本中。 |
| F03-07 · P3 补偿指标 | 通过 · `fd2e4ad` | [仓储聚合](../backend/internal/repo/bunstore/pending_revocation.go)区分总量和到期数；批次实测 PG/MySQL 的 `/metrics` 均为总量 170、到期 150、批次 100，执行后库内剩 70。[补偿器回归](../backend/internal/revocation/compensator_test.go)覆盖全退避、恢复、统计失败和关闭指标。 |
| F03-08 · P3 脚本检查 | 通过 · `e170701` | 本轮对全部 16 个 Shell 脚本和 3 个工作流执行 ShellCheck 0.12.0、actionlint 1.7.12，原 9 条告警清零。迁移失败、超时、非法历史变更等负向断言仍生效。 |

## 本轮验证范围

| 检查 | 结果 |
|---|---|
| [CI #179](https://github.com/xjx1234/Studiory/actions/runs/51255805688) · `d997f51` | 6/6 成功。核对到双引擎集成和 HTTP E2E、lint、构建、Docker 镜像与依赖检查均执行通过。 |
| [Acceptance #6](https://github.com/xjx1234/Studiory/actions/runs/51255805764) · `d997f51` | 2/2 成功。kind 发布与网络策略、Compose 初始化、新项目改名与 CRUD、k6 短测和报告上传均通过。上轮 #5 失败的改名流程本次通过，后续短测未跳过。 |
| [Migrations #19](https://github.com/xjx1234/Studiory/actions/runs/51248845200) · `e170701` | 3/3 成功，含不可变检查、升级和漂移。不是 HEAD 的运行。已核对该提交至 `d997f51` 的迁移目录、声明式 schema、迁移脚本、镜像构建文件和工作流无差异。 |
| 本机 Go 1.26.12 | 全量 `go test -count=1 -race -covermode=atomic -coverprofile=coverage.out ./...` 通过，语句覆盖率 **72.6%**（初评 72.5%）。集成与进程 E2E 未合并计入覆盖率。`go vet -tags=integration ./...`、改名工具 vet、双标签 lint 与 `make openapi-check` 均通过。 |
| 本机其他检查 | `make docs-check`、多版本迁移回归、当前历史基线比对及 K8s 离线清单与发布分支测试均通过。本机没有 Docker，容器运行结论取自上述远端任务。 |

## FINAL-04 发布前核对

1. **固定发布快照。** 复核时远端 `main` 为 `d997f51`，只有历史迁移标签 `migrations-baseline-20261126`，未见 `v*` 应用标签。将 [Unreleased](../CHANGELOG.md) 整理为正式发行记录，在最终发布提交核对 CI；如有代码变更，重跑对应验收。发布时为同一已验收提交创建应用版本和新的迁移基线标签，保留旧标签。直接推送后的 CI 不等同于合并前拦截；仓库保护规则需由维护者确认，见[部署手册](deploy.md#迁移不可变闸门github-侧)。
2. **说明升级影响。** 下游自定义仓储需核对 `UserRepo.UpdateProfile` 的指针参数、`PendingRevocationRepo.Counts` 和补偿观察者接口。原 `session_revocation_pending` 现在统计总积压，旧的批次查询应切到 `session_revocation_batch_size`；共享数据库的多个副本不能直接相加，见[指标口径](metrics.md#会话吊销补偿revocation)。
3. **核对部署预算。** 默认 HTTP 排空上限 30s，K8s 宽限期 50s、Compose 45s。调整 `SERVER_WRITE_TIMEOUT` 时同步核对外层时限。k6 短测只验证流程和断言，不提供生产容量承诺。

---

## 初评复现记录（仅供追溯）

> 以下为 `bf204bb` 的**历史结果**，不是现行问题清单。两项 P1 当时阻止了发布建议，修复和验收结果见上表。下文的「当前」「已有」均指初评版本。

### F03-01 · 两次成功的 PATCH 只保留一次修改

- **实测**：临时 PostgreSQL 16.16、Redis 7.4 和本机 API。顺序提交昵称、头像时均保留。并发对照中，测试事务先锁定该行，让两次独立 PATCH 都完成读取并等待写入，再释放行锁。两次均为 HTTP 200、业务码 0，最终头像更新，但昵称从 `changed` 变回 `initial`。锁只用来固定交错顺序，不改数据。
- **原因**：[用户服务](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/service/user/service.go#L112-L130)先读两列，用旧值补齐未传字段；[用户仓储](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/repo/bunstore/user_repo.go#L94-L96)再同时写回两列。Go race 检测不覆盖这种跨数据库语句的逻辑冲突。
- **建议**：把可选字段传到仓储，参考 [Todo 的按列更新](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/repo/bunstore/todo_repo.go#L81-L105)，仅为非 nil 字段生成 SET。此问题不需要先引入全局乐观锁。补双引擎回归，断言最终持久化结果而非只看响应码。

### F03-02 · 最早基线只能保护当时已有的文件

- **实测**：在独立的合成 Git 仓库里，第一版含迁移 A，第二版新增 B，各有基线标签。第三次提交只改 B 的注释，当前脚本通过；对照组改 A 则被拒绝。未修改本仓库历史或迁移。
- **原因**：评审基线的[不可变检查](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/scripts/check_migrations_immutable.sh#L63-L75)只比较最早可达标签与 HEAD。相对于该标签，B 的后续版本仍显示为新增。当前基线含 PG 1–6、MySQL 1；PG 7–9、MySQL 2–6 的 16 个 up/down 文件均不在这份快照中。结构漂移检查也不等同于历史 SQL 字节不变。
- **建议**：保留最早快照给[升级回放](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/scripts/migration_upgrade_test.sh#L42-L48)；不可变检查另与受保护的发布快照逐一核对，或以受保护主分支基准保证合入后只追加。版本发布时确认新的保护范围已生效。仅新增标签、但继续只读最早标签不能解决该问题。

### F03-03 · 静态数据翻页也会重复

- **SQL 对照实测**：在同一临时 PG 库构造 10,000 名用户，按序号模 10 分配十组创建时间。按[后台用户列表](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/repo/bunstore/user_repo.go#L106-L112)的三列模糊过滤和排序，`fixture-1` 命中 1,112 条。每页 20 条，读取期间无写入。第 21 页执行计划从索引扫描切到顺序扫描加排序，出现 12 条已读记录；前 420 条只有 408 个不同 ID。改为 `created_at DESC, id DESC` 后为 420 个不同 ID。具体切换页依执行计划而异。
- **建议**：同步调整[用户列表](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/repo/bunstore/user_repo.go#L109)、[Todo](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/repo/bunstore/todo_repo.go#L29-L38)和[生成模板](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/scripts/new_module.py#L252)。后两处为同形代码，未分别实测。先补同时间戳用例，不必为此改变分页 API。若要处理翻页期间新增或删除记录，再独立评估游标分页。

### F03-04 · Redis 不响应时，就绪探针晚于自身预算

- **实测**：暂停临时 Redis 进程，保留已建立的连接。两轮 `/ready` 均在约 3.003 秒后返回 503，Redis 项分别为 3000、3001 ms；`/health` 仍为 200，恢复进程后 `/ready` 回到 200。与现有 k6 的「停止进程、连接立即失败」不同。
- **原因**：[就绪处理器](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/http/health.go#L52-L82)传入 2 秒 context 但仍等待所有检查返回；[Redis 客户端](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/store/redis.go#L19-L37)设置读写超时，没有显式开启该版本客户端的 `ContextTimeoutEnabled`。[部署清单](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/deploy/k8s/api-deployment.yaml#L81-L88)的就绪超时为 3 秒，可能在拿到明细前就终止探测。
- **建议**：验证读写、重试和连接建立路径对剩余预算的遵守程度。优先让探针 I/O 可取消；若调整共享客户端，回归普通请求和补偿任务。不要只放大 Kubernetes 超时或遗留无界后台探针。

### F03-05 · 在途长请求未排空，进程仍报告安全退出

- **实测**：回环 SMTP 测试端仅接受连接、不发问候语，不向外发送邮件。设置合法的发送超时 14 秒、拨号 5 秒、发码预算 20 秒；确认发码请求已连接后向测试 API 发送 SIGTERM。约 10.03 秒后客户端收到 `RemoteDisconnected`，服务先记录 `context deadline exceeded`，随后记录「服务已安全退出」，退出码为 0。这是长请求测试，并非断言默认每次发码都会中断。
- **原因**：[入口](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/main.go#L72-L81)的 HTTP 排空期固定为 10 秒，[App.Shutdown](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/app/app.go#L466-L474)只记录错误就继续释放资源。[已有停机 E2E](../backend/e2e/shutdown_test.go)验证快速完成的登录，不能代表合法长请求。
- **建议**：显式决定允许排空的时长和超时后的行为，将错误返回入口并区分日志；同步核算 [K8s 宽限期](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/deploy/k8s/api-deployment.yaml#L50-L52)中的 preStop、HTTP、补偿器和追踪刷新耗时。仅把 HTTP 改成 20 秒会挤占现有 30 秒总窗口。

### F03-06 · 示例可以删除，生成器却离不开示例

- **实测**：在 `git archive` 临时副本中，仅移除 Todo 的 service 构造和模块注册两行，运行 `make new-module NAME=product`，预检即报 `todoSvc 构造 锚点匹配 0 次`。这是最小依赖复现，并非完整删除示例后编译的结果。
- **原因与建议**：[示例删除说明](examples/todo-module.md#如何删除示例)允许下游移除 Todo，而[生成器](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/scripts/new_module.py#L2013-L2043)还依赖其构造、注册和仓储接口，测试装配与 conformance 也依赖 Todo。改用独立、稳定的生成标记。短期先告知使用者保留示例及历史 SQL，避免照删除说明操作后无法继续生成模块。

### F03-07 · 指标不等于实际积压

[补偿器](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/revocation/compensator.go#L213-L224)上报的是本轮返回行数，[仓储](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/backend/internal/repo/bunstore/pending_revocation.go#L72-L81)只查到期任务并限制批次。默认上限 100，全部退避时读数可为 0，而数据库仍有待办。此为代码推导，不是消息丢失。先修正[指标说明](metrics.md)和[会话手册](session.md)的解释；需要精确总量时再增加低频统计，不对每个业务请求做 COUNT。

### F03-08 · 仓库级静态检查与当前 CI 口径不同

ShellCheck 0.12.0 对 [atlas-drift.sh](../scripts/atlas-drift.sh)、[atlas-gen.sh](../scripts/atlas-gen.sh)、[migration_upgrade_test.sh](../scripts/migration_upgrade_test.sh) 共报 8 条告警；actionlint 1.7.12 联动 ShellCheck 对 [ci.yml](https://github.com/xjx1234/Studiory/blob/bf204bbf0c4d697c20f7c272ea90d5cfa94276a8/.github/workflows/ci.yml#L273) 再报 1 条。主要是 `pipefail` 下 `grep -q` 早退可能使上游收到 SIGPIPE，以及 `ls | grep` 解析文件名。属于潜在误判风险，未观察到这次 CI 因此失败。

## 初评验证范围

- 基线 342 个跟踪文件，其中 Go 文件 216 个、`_test.go` 文件 106 个。按入口、业务、存储、测试、生成器与交付链路抽查关键实现，不宣称逐行证明全部行为。
- 本机 Go 1.26.12：在 `backend` 执行 `go test -count=1 -race -covermode=atomic -coverprofile=coverage.out ./...`，语句覆盖率 **72.5%**；`go vet -tags=integration ./...`、两套 `make lint` 检查、`make openapi-check` 通过。覆盖率不合并独立的数据库集成与进程 E2E；例如 bunstore 的 12.5% 仅是本轮单测口径。
- 本地 `make docs-check`、迁移不可变脚本在当前历史上的正常用例、K8s 离线清单和发布分支检查均通过。评审时工作区另有文档整理，文档检查以工作区为准，未纳入基线提交评分。
- 远端 [CI #173](https://github.com/xjx1234/Studiory/actions/runs/51241806264) 6/6、[Acceptance #2](https://github.com/xjx1234/Studiory/actions/runs/51241806274) 2/2 通过，含双引擎集成及 E2E、Compose、新项目验收、kind 和 k6 短测。本机未运行 Docker；新增的并发和分页复现仅在 PostgreSQL 执行。最近的 [Migrations #18](https://github.com/xjx1234/Studiory/actions/runs/50977738712) 通过于 `34dcf11`，不是本次 HEAD 的运行；两提交间迁移和声明式 schema 无差异。
