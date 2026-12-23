# FINAL-03：Go API 脚手架发布前质量复核

评审基线：`bf204bb`（2026-12-23）。评审对象是可复用脚手架，不是某个业务系统的生产容量或合规认证。下文记录的是基线行为，非修复记录；源码行号也以该提交为准。

**86/100。适合开始新项目开发，建议暂缓标记 v1.0.0。** 主要原因是用户资料在并发更新时可能丢失已确认的修改，以及现有迁移检查不能完整保护此后发布的版本。两项都已在隔离环境复现。没有证据表明仓库已经改写过这些迁移。

## 评分依据

按维度直接累加，非覆盖率换算。P1 建议作为稳定版发布条件；P2 是已知功能或运维边界，按适用场景修复或明确限制；P3 为维护项。

| 维度 | 得分 | 判断依据 |
|---|---:|---|
| 架构与维护 | 14/15 | HTTP 模块化、业务层领域错误、仓储工厂与依赖约束清晰。配置、装配和生成模板仍较集中。 |
| 功能与数据一致性 | 16/20 | 管理审计、变更和吊销登记同事务；双引擎共享契约。并发 PATCH 和并列时间分页有可复现的错误。 |
| 故障恢复与生命周期 | 16/20 | 有持久化重试、多副本测试和启动补偿；慢 Redis 与长请求停机的实际行为不符合预期。 |
| 测试与交付 | 18/20 | 双数据库 E2E、race、OpenAPI、kind 和新项目验收均有实证；历史迁移的不可变检查仍有范围缺口。 |
| 新项目开发体验 | 13/15 | 改名、生成模块与实际 CRUD 的默认路径通过；删除可选 Todo 后，生成器仍依赖它。 |
| 文档与可观测性 | 9/10 | ADR、部署手册、日志、指标与追踪齐备；补偿批次大小和总积压的含义需区分。 |
| **合计** | **86/100** | 不因明确排除的 Dependabot、Grafana 看板和告警模板扣分。 |

## 任务与验收口径

| 编号 | 优先级 | 任务 | 验收条件 |
|---|---|---|---|
| F03-01 | P1 | 资料 PATCH 只写显式提交的列 | PG、MySQL 两请求并发修改不同字段，两者均保留；显式清空和不存在用户的行为不变。 |
| F03-02 | P1 | 分开管理历史升级起点和不可变迁移集合 | 有两个已发布版本时，修改、删除、改名任一版本的 up/down SQL 均失败；新增下一版本仍可通过。 |
| F03-03 | P2 | 给分页排序增加唯一的次排序键 | 在静态数据集上按页读完所有匹配项，无重复、无漏项；管理员、Todo 和新生成模块都覆盖。 |
| F03-04 | P2 | 让就绪探针真正遵守两秒预算 | Redis 连接保持但不回包时，在 2 秒加少量调度余量内返回 503 和依赖明细，早于 K8s 的 3 秒超时。 |
| F03-05 | P2 | 协调停机窗口与发码请求预算 | 慢请求在约定排空窗口内完成；超过预算后按明确策略取消或强制关闭，不再记录无条件成功。 |
| F03-06 | P2 | 新模块生成不依赖可选 Todo | 临时副本移除示例后，仍可生成第二个业务模块、编译和运行单测；历史迁移不被删除。 |
| F03-07 | P3 | 区分本轮提取量与实际待补偿量 | 150 条到期、20 条退避时，能区分批次 100、到期 150 和总量 170；明确多副本口径。 |
| F03-08 | P3 | 清理 Shell 与工作流静态检查告警 | 全量 ShellCheck、actionlint 通过；保留原有失败分支和返回码。 |

## 复现记录与修复建议

### F03-01 · 两次成功的 PATCH 只保留一次修改

- **实测**：临时 PostgreSQL 16.16、Redis 7.4 和本机 API。顺序提交昵称、头像时均保留。并发对照中，测试事务先锁定该行，让两次独立 PATCH 都完成读取并等待写入，再释放行锁。两次均为 HTTP 200、业务码 0，最终头像更新，但昵称从 `changed` 变回 `initial`。锁只用来固定交错顺序，不改数据。
- **原因**：[用户服务](../backend/internal/service/user/service.go#L112-L130)先读两列，用旧值补齐未传字段；[用户仓储](../backend/internal/repo/bunstore/user_repo.go#L94-L96)再同时写回两列。Go race 检测不覆盖这种跨数据库语句的逻辑冲突。
- **建议**：把可选字段传到仓储，参考 [Todo 的按列更新](../backend/internal/repo/bunstore/todo_repo.go#L81-L105)，仅为非 nil 字段生成 SET。此问题不需要先引入全局乐观锁。补双引擎回归，断言最终持久化结果而非只看响应码。

### F03-02 · 最早基线只能保护当时已有的文件

- **实测**：在独立的合成 Git 仓库里，第一版含迁移 A，第二版新增 B，各有基线标签。第三次提交只改 B 的注释，当前脚本通过；对照组改 A 则被拒绝。未修改本仓库历史或迁移。
- **原因**：评审基线的[不可变检查](../scripts/check_migrations_immutable.sh)（`bf204bb` 第 63–75 行）只比较最早可达标签与 HEAD。相对于该标签，B 的后续版本仍显示为新增。当前基线含 PG 1–6、MySQL 1；PG 7–9、MySQL 2–6 的 16 个 up/down 文件均不在这份快照中。结构漂移检查也不等同于历史 SQL 字节不变。
- **建议**：保留最早快照给[升级回放](../scripts/migration_upgrade_test.sh#L42-L48)；不可变检查另与受保护的发布快照逐一核对，或以受保护主分支基准保证合入后只追加。版本发布时确认新的保护范围已生效。仅新增标签、但继续只读最早标签不能解决该问题。

### F03-03 · 静态数据翻页也会重复

- **SQL 对照实测**：在同一临时 PG 库构造 10,000 名用户，按序号模 10 分配十组创建时间。按[后台用户列表](../backend/internal/repo/bunstore/user_repo.go#L106-L112)的三列模糊过滤和排序，`fixture-1` 命中 1,112 条。每页 20 条，读取期间无写入。第 21 页执行计划从索引扫描切到顺序扫描加排序，出现 12 条已读记录；前 420 条只有 408 个不同 ID。改为 `created_at DESC, id DESC` 后为 420 个不同 ID。具体切换页依执行计划而异。
- **建议**：同步调整[用户列表](../backend/internal/repo/bunstore/user_repo.go#L109)、[Todo](../backend/internal/repo/bunstore/todo_repo.go#L29-L38)和[生成模板](../scripts/new_module.py#L252)。后两处为同形代码，未分别实测。先补同时间戳用例，不必为此改变分页 API。若要处理翻页期间新增或删除记录，再独立评估游标分页。

### F03-04 · Redis 不响应时，就绪探针晚于自身预算

- **实测**：暂停临时 Redis 进程，保留已建立的连接。两轮 `/ready` 均在约 3.003 秒后返回 503，Redis 项分别为 3000、3001 ms；`/health` 仍为 200，恢复进程后 `/ready` 回到 200。与现有 k6 的「停止进程、连接立即失败」不同。
- **原因**：[就绪处理器](../backend/internal/http/health.go#L52-L82)传入 2 秒 context 但仍等待所有检查返回；[Redis 客户端](../backend/internal/store/redis.go#L19-L37)设置读写超时，没有显式开启该版本客户端的 `ContextTimeoutEnabled`。[部署清单](../deploy/k8s/api-deployment.yaml#L81-L88)的就绪超时为 3 秒，可能在拿到明细前就终止探测。
- **建议**：验证读写、重试和连接建立路径对剩余预算的遵守程度。优先让探针 I/O 可取消；若调整共享客户端，回归普通请求和补偿任务。不要只放大 Kubernetes 超时或遗留无界后台探针。

### F03-05 · 在途长请求未排空，进程仍报告安全退出

- **实测**：回环 SMTP 测试端仅接受连接、不发问候语，不向外发送邮件。设置合法的发送超时 14 秒、拨号 5 秒、发码预算 20 秒；确认发码请求已连接后向测试 API 发送 SIGTERM。约 10.03 秒后客户端收到 `RemoteDisconnected`，服务先记录 `context deadline exceeded`，随后记录「服务已安全退出」，退出码为 0。这是长请求测试，并非断言默认每次发码都会中断。
- **原因**：[入口](../backend/main.go#L72-L81)的 HTTP 排空期固定为 10 秒，[App.Shutdown](../backend/internal/app/app.go#L466-L474)只记录错误就继续释放资源。[已有停机 E2E](../backend/e2e/shutdown_test.go)验证快速完成的登录，不能代表合法长请求。
- **建议**：显式决定允许排空的时长和超时后的行为，将错误返回入口并区分日志；同步核算 [K8s 宽限期](../deploy/k8s/api-deployment.yaml#L50-L52)中的 preStop、HTTP、补偿器和追踪刷新耗时。仅把 HTTP 改成 20 秒会挤占现有 30 秒总窗口。

### F03-06 · 示例可以删除，生成器却离不开示例

- **实测**：在 `git archive` 临时副本中，仅移除 Todo 的 service 构造和模块注册两行，运行 `make new-module NAME=product`，预检即报 `todoSvc 构造 锚点匹配 0 次`。这是最小依赖复现，并非完整删除示例后编译的结果。
- **原因与建议**：[示例删除说明](examples/todo-module.md#如何删除示例)允许下游移除 Todo，而[生成器](../scripts/new_module.py#L2013-L2043)还依赖其构造、注册和仓储接口，测试装配与 conformance 也依赖 Todo。改用独立、稳定的生成标记。短期先告知使用者保留示例及历史 SQL，避免照删除说明操作后无法继续生成模块。

### F03-07 · 指标不等于实际积压

[补偿器](../backend/internal/revocation/compensator.go#L213-L224)上报的是本轮返回行数，[仓储](../backend/internal/repo/bunstore/pending_revocation.go#L72-L81)只查到期任务并限制批次。默认上限 100，全部退避时读数可为 0，而数据库仍有待办。此为代码推导，不是消息丢失。先修正[指标说明](metrics.md)和[会话手册](session.md)的解释；需要精确总量时再增加低频统计，不对每个业务请求做 COUNT。

### F03-08 · 仓库级静态检查与当前 CI 口径不同

ShellCheck 0.12.0 对 [atlas-drift.sh](../scripts/atlas-drift.sh)、[atlas-gen.sh](../scripts/atlas-gen.sh)、[migration_upgrade_test.sh](../scripts/migration_upgrade_test.sh) 共报 8 条告警；actionlint 1.7.12 联动 ShellCheck 对 [ci.yml](../.github/workflows/ci.yml#L273) 再报 1 条。主要是 `pipefail` 下 `grep -q` 早退可能使上游收到 SIGPIPE，以及 `ls | grep` 解析文件名。属于潜在误判风险，未观察到这次 CI 因此失败。

## 验证范围

- 基线 342 个跟踪文件，其中 Go 文件 216 个、`_test.go` 文件 106 个。按入口、业务、存储、测试、生成器与交付链路抽查关键实现，不宣称逐行证明全部行为。
- 本机 Go 1.26.12：在 `backend` 执行 `go test -count=1 -race -covermode=atomic -coverprofile=coverage.out ./...`，语句覆盖率 **72.5%**；`go vet -tags=integration ./...`、两套 `make lint` 检查、`make openapi-check` 通过。覆盖率不合并独立的数据库集成与进程 E2E；例如 bunstore 的 12.5% 仅是本轮单测口径。
- 本地 `make docs-check`、迁移不可变脚本在当前历史上的正常用例、K8s 离线清单和发布分支检查均通过。评审时工作区另有文档整理，文档检查以工作区为准，未纳入基线提交评分。
- 远端 [CI #173](https://github.com/xjx1234/Studiory/actions/runs/51241806264) 6/6、[Acceptance #2](https://github.com/xjx1234/Studiory/actions/runs/51241806274) 2/2 通过，含双引擎集成及 E2E、Compose、新项目验收、kind 和 k6 短测。本机未运行 Docker；新增的并发和分页复现仅在 PostgreSQL 执行。最近的 [Migrations #18](https://github.com/xjx1234/Studiory/actions/runs/50977738712) 通过于 `34dcf11`，不是本次 HEAD 的运行；两提交间迁移和声明式 schema 无差异。
