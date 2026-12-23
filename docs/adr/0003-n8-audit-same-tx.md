# ADR 0003: N-8 审计同事务（fail-closed）与 before 快照修复

- 状态：Accepted（2026-12-10）
- 日期：2026-12-10
- 相关：[ADR 0002](0002-bun-step3-4-boundaries.md)、[多数据库迁移记录](../archive/db-migration-todos.md)、[CODE_REVIEW](../archive/CODE_REVIEW.md)、[指标](../metrics.md)、[admin 示例](../examples/admin-user-management.md)

## 背景

N-8（[CODE_REVIEW](../archive/CODE_REVIEW.md)）：admin 改角色/禁用后 `recordAudit` 在业务语句提交之后单独执行，失败只记日志并继续——「变更已生效、审计缺失」的窗口存在且不阻塞响应。T4-3 已落过渡观测（`admin_audit_write_failed_total{reason}` + 告警 + 按日志补录），但行为仍是 fail-open。

T2-8 重估结论（记于 ADR 0002 修订）：bunstore 侧机制成本低——事务作用域 `Store` 可按 tx 构造任意 repo，`UpdateRole`/`UpdateStatus` 已经 `withAdminTx` 复用外层事务；落地受阻于三件事：(a) 事务运行器接口属 `repo.Storage` 契约级变更，须先立 ADR；(b) 当时还有手写 MySQL 第二实现需对称修改（T3-4 后已删，现存唯一 bun 实现）；(c) 「审计失败回滚业务」是需要明确的行为决策。T2-8 同时指出：同事务应顺带修复 service 在事务外读 before 快照的竞态。

现状调用链（`internal/service/admin/service.go`）：校验 → 事务外 `GetByID` 取 before 快照（404 判定）→ `UpdateRole`/`UpdateStatus`（仓储内部事务：锁 active admin 全集 → last-admin 守卫 → 更新 → 回查）→ `recordAudit`（独立语句）→ Redis 吊销 → 响应 `sessions_revoked`。三个由接缝决定的既有约束：

- MySQL `runTx` 对 InnoDB 死锁（1213）整事务重试，最多 3 次、第 n 次失败后等待 n×10ms；闭包必须无 DB 外副作用，否则副作用随重试重复。1205 锁等待超时不重试。
- PG `runTx` 为 READ COMMITTED、不重试——死锁（40P01）一旦泄漏给调用方就是 500，锁序必须无环。
- `lockActiveAdminIDs` 以固定 id 顺序 `FOR UPDATE` 锁定全部 active admin，last-admin 守卫与并发管理操作的串行化都靠这把批次锁；它不锁定非 admin 的目标行。

## 决策

1. **新接缝：`UserAuditTxRunner`（窄接口）**
   - `repo/tx.go` 新增，`repo.Storage` 嵌入（本 ADR 即 T2-8 要求的先行契约决策）：

     ```go
     // UserAuditTxRunner 在单事务内执行用户变更与审计写入。
     type UserAuditTxRunner interface {
         WithUserAuditTx(ctx context.Context, fn func(UserRepo, AdminAuditRepo) error) error
     }
     ```

   - bunstore 实现与 `WithUserOAuthTx` 同构：`runTx` 开事务，构造 tx 作用域 `Store`（`idb=tx`），向闭包传 `txStore.Users(), txStore.Audit()`；闭包返回错误即回滚。
   - 不用通用 `WithTx(ctx, fn func(Storage) error)`：repo 全集进闭包会诱导跨聚合隐式事务，并把「闭包无副作用」的 MySQL 重试前提变成每个调用方的自觉；窄接口把「哪些操作允许同事务」固化成可审计的清单，与既有 `UserOAuthTxRunner` 的边界风格一致。

2. **before/after 在事务内锁后读取（修复 stale-before 竞态）**
   - `UserRepo.UpdateRole`/`UpdateStatus` 返回值改为 `(*repo.UserChange, error)`（`UserChange{Before, After *repo.User}`）；before 在管理锁之后、更新之前读取，after 沿用统一写路径的 Exec 后回查（ADR 0002 决策 3）。
   - 仓储内锁序（唯一全局顺序）：(1) `lockActiveAdminIDs` 按 id 锁定全部 active admin；(2) 按 id 对目标行 `SELECT ... FOR UPDATE` 锁定后读 before；(3) 更新 → 回查 after。目标是 active admin 时，第 (2) 步是同事务内的可重入加锁（该行已在批次锁内，不新增等待）——实现统一走 FOR UPDATE，不做「是否已在集合内」的分支，语义等价且少一条路径。
   - 为什么 before 不能由 service 读：service 的任何预读都发生在批次锁之前，竞态原样保留；若改为 service 先锁目标行再调仓储，锁序变成「目标行 → 批次锁」，交叉管理操作（管理员 A 改 B、B 改 A）各持对方目标行再等批次锁，PG 无重试兜底，40P01 直接 500。锁序只能收在仓储内部、批次锁在前；批次锁之后目标行再加锁是安全的——现有其他写路径（资料/密码/OAuth 绑定）都只锁单行且从不持有批次锁，不与本锁序成环。
   - service 删除事务外 `GetByID` 预读；404 由锁内读取的 `ErrNotFound` 决定，错误码不变。`ErrLastAdmin` 守卫语义不变：先锁全量防止并发出现第二个 active admin，再判目标是否最后一个。
   - no-op 更新（值未变化）仍产生 before==after 的审计记录，与现状一致。

3. **fail-closed：审计失败回滚业务变更**
   - 事务边界与顺序：校验入参 → 解析 operator（`invalid_actor` 在此拒绝，见下）→ 开启 `WithUserAuditTx` → 闭包内：批次锁 → 目标读（404）→ last-admin 守卫 → 更新 → 审计 `Create` → 闭包返回。
   - 审计失败 = 返回错误 = 整事务回滚 = 用户变更未生效；handler 返回 500。管理 PATCH 端点因此新增「审计存储失败 → 500 且无副作用」的失败模式（此前为 200 + 指标/日志）。
   - 选 fail-closed 的理由：审计的目的是特权操作的可追责性，「变更成功、审计丢失」正是 N-8 要消灭的静默漂移，指标+告警只能事后发现、不能弥补。管理操作频率低；审计与业务同库同事务，业务语句成功而审计语句失败本身意味着系统性故障（约束/数据问题），此时宁可拒绝而不是带病返回成功。T4-3 的指标随之从「成功但漏审」改为「失败且已回滚」的计数。
   - `invalid_actor`（操作者 UUID 解析失败，正常装配下不应发生——middleware 已验 JWT）：在开事务前拒绝，返回 500，指标 reason=`invalid_actor`；不写 operator 为 NULL 的审计行——无主的审计记录不可追责，等于没有审计，还让响应假装成功。语义从「跳过审计继续执行」变为「拒绝操作」。
   - 非审计失败（404 / last-admin / 入参校验）：闭包返回既有错误码，不写审计、不记审计指标（没有发生审计写入失败）。

4. **闭包纯净性与指标时点（MySQL 重试约束）**
   - 闭包只做 DB 读写：Redis 吊销、指标、`LogInternal` 全部在 `WithUserAuditTx` 返回之后。MySQL 1213 整事务重试最多 3 次，闭包内副作用会重复触发。
   - 指标按最终错误记一次：闭包内用哨兵错误包装审计失败（如 `errAuditWrite`），service 在 runner 返回后用 `errors.Is` 判定；不用闭包内布尔标志——重试尝试的残留状态会误报。
   - 重试安全性：InnoDB 死锁时整个事务已被引擎回滚，重跑闭包不会留下半写状态或重复审计行（审计 `Create` 位于闭包末尾，重试从批次锁开始重放）。
   - PG 不重试：决策 2 的锁序是唯一防线；40P01 若出现即视为锁序缺陷，不允许靠重试掩盖。

5. **Redis 吊销与响应语义保持不变**
   - 会话吊销（`RevokeAll`）与 `revoke:uid` 键写入仍在提交后执行，不进事务闭包（跨存储、不享 DB 回滚，重试会重复执行）。
   - 失败仍以 `sessions_revoked=false` 暴露给调用方（T4-2 语义）；审计失败回滚时不会发生吊销——变更未生效，无需吊销。
   - 顺序固定：事务提交 → 吊销 → 响应。

6. **测试门禁（N8-1 验收口径）**
   - 单测（假 repo / 假 runner）：审计失败 → service 返回 `ErrInternal` 且无成功结构；`invalid_actor` 不开启事务、不调用吊销；指标恰记一次（含 runner 模拟「先 1213 后成功」时不得记 `create_failed`）；404/last-admin 不记审计指标。
   - conformance（integration，双引擎）：正向——`WithUserAuditTx` 内更新 + 审计提交后两者同时可见；负向——用外键违例强制审计 `Create` 失败（`operator_id` 填不存在的 UUID；`admin_audit_logs` 两个外键均 `REFERENCES users(id) ON DELETE SET NULL`），断言用户行未变、无审计行、错误返回，且不被 `wrapErr` 误映射为 `ErrNotFound`/`ErrAlreadyExists`。
   - 并发冒烟（双引擎）：交叉管理操作（A 改 B、B 改 A 并发多轮）不向调用方泄漏死锁错误——PG 无重试，是锁序缺陷的直接信号；MySQL 依靠 1213 重试兜底，重试耗尽同样必须报错。
   - 回归：`UpdateRole`/`UpdateStatus` 签名变更按编译错误全量更新调用点（admin service、`conformance/users.go`、`mysqlharness` 引擎细节测试、service 单测；conformance 是引擎 oracle，签名变化不改断言口径）；`go test ./...`、lint 双 tag、`go vet -tags=integration`、CI 六 job 全绿。

7. **文档与评审同步（实施时，不随本 ADR）**
   - [指标](../metrics.md)：`reason` 语义更新——`create_failed`=变更已回滚、`invalid_actor`=操作被拒绝。
   - [admin 示例](../examples/admin-user-management.md)：安全约束「审计与变更不在同一事务」反转为同事务 fail-closed 语义。
   - OpenAPI：管理 PATCH 端点如未覆盖，补审计失败 500 的响应说明。
   - [CODE_REVIEW](../archive/CODE_REVIEW.md) N-8 → 已修复；本 ADR 的落地勾选同步到[迁移记录](../archive/db-migration-todos.md) N8-1。

## 后果

- `repo.Storage` 增加第二个事务运行器；`repo.UserRepo` 的 `UpdateRole`/`UpdateStatus` 返回类型变化，调用点集中且都有测试覆盖。
- 管理 PATCH 新增低概率 500 失败模式（审计同库写失败）；e2e 的 admin 流程不变——正常路径审计照写。
- 无 schema/迁移变更；事务多一条 INSERT，锁范围不扩大（批次锁已存在）。
- stale-before 竞态随 before 读入锁内消失：审计 before 恒为本次事务实际观察到的状态。
- `recordAudit` 收编进事务闭包（保留 `AuditObserver` 注入）；service 删除事务外预读。

## 备选与否决理由

- **通用 `WithTx(fn func(Storage) error)`**：repo 全集进闭包，跨聚合隐式事务无所约束；「闭包无副作用」从接口层不可见，MySQL 重试约束外溢到每个调用方。
- **只同事务、不搬 before（保留事务外预读）**：竞态保留；T2-8 已明确同事务应顺带修复，半程方案等于再欠一笔账。
- **service 先 `GetByIDForUpdate` 再调仓储**：锁序反转（目标行先于批次锁），交叉管理操作在 PG 上无重试兜底，直接 500。
- **SERIALIZABLE 隔离**：批次锁已提供管理操作所需的串行化点；升级隔离级别只会把冲突面扩大到无关读写并引入序列化失败重试。
- **审计失败仍返回 200（现状 fail-open）**：正是 N-8 本身；指标+告警只能事后发现，不能替代同生共死。
- **operator 解析失败写 NULL 审计行**：不可追责的审计等于没有审计，还让响应假装成功。
- **outbox/异步审计**：多一张表、投递链路与延迟窗口；管理操作低频，同库事务是最短路径。

## 验证记录（2026-12-11 实施确认）

- 外键违例不被误映射：conformance `UserAuditTxAuditFailureRollsBack`（不存在的 `operator_id` 触发 23503/1452）在本机 PG16 与 CI MySQL 双引擎通过，返回错误非 `ErrNotFound`/`ErrAlreadyExists`，用户行未变、无审计行。
- 并发冒烟无死锁泄漏：`UserAuditTxCrossAdminConcurrent`（两名 active admin 5 轮互降）本机 PG16 通过——每轮恰 1 成功 + 1 `ErrLastAdmin`，批次锁串行化下零 40P01；CI 在 MySQL 上跑同一用例，1213 重试耗尽同样判失败。
- MySQL 重试不重复计数：单测 `TestSetStatus_AuditFailureAfterRetrySucceeds`（runner 模拟「先 1213 后成功」）断言不记 `create_failed` 且审计行恰 1；`TestWriteAuditKeepsErrorChain` 锁定双 `%w` 错误链（方言层 `errors.As` 可识别审计 INSERT 自身的 1213）。
- 跨 tag 编译：`go vet -tags=integration` 与 golangci-lint 双 tag 均 0 issues；CI lint / integration job 全绿。

本 ADR 自 2026-12-10 起生效；N8-1 于 2026-12-11 按此边界实施完成（CI run `48723270790` 六 job 全绿），CODE_REVIEW N-8 转「已修复」。

## 修订（ADR 0006，2026-12-16）

`WithUserAuditTx` 的闭包签名由 `fn(UserRepo, AdminAuditRepo) error` 扩展为
`fn(UserRepo, AdminAuditRepo, PendingRevocationRepo) error`：后台改角色/禁用的会话吊销请求
也必须在同一事务内持久化（[ADR 0006](0006-session-revocation-outbox.md)）。
上文「决策 1」里的代码片段是该 ADR 立时的形态，阅读时以 `repo/tx.go` 与 ADR 0006 为准；
其余决策（fail-closed、before 快照、闭包纯净性）不变。
