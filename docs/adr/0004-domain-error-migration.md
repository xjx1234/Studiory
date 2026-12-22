# ADR 0004: 领域错误模型（domainerr）全模块迁移与 wire 兼容边界

- 状态：Accepted（2026-12-11；实施：todo `42a3b58`/`0d29676`、user `3cf59d5`、
  admin `82322f2`、auth `1728b3f`、收尾清理 `55c4469`。评审记录：wire 由
  `internal/http/errors_test.go` 全量锁定；depguard `service-no-errcode` 已实测生效）
- 日期：2026-12-11
- 相关：[CODE_REVIEW](../archive/CODE_REVIEW.md) §7.4 P2-1、[architecture](../architecture.md)、[ADR 0002](0002-bun-step3-4-boundaries.md)

## 背景

P2-1（[CODE_REVIEW](../archive/CODE_REVIEW.md)）：service 直接返回 `*errcode.Error`（携带 HTTPStatus
与 i18n MsgID），领域层与传输层耦合；错误只能靠全局 errcode 指针比较；换协议（gRPC/CLI）
要重写整条错误链路。

试点已落地（2026-11-27，`42a3b58` / `0d29676`）：

- 新增 `internal/service/domainerr`（`Code` + 仅供日志的 `Msg`/cause），`CodeOf`/`IsCode`
  沿 `%w` 链识别，typed-nil 安全；
- `internal/http/errors.go` 集中映射 `domainerr.Code → errcode.Error`，`failDomain` 统一
  出口（5xx 补一条带 `request_id` 的日志），未识别错误回退 500 并有映射遍历测试兜底；
- todo 模块完成纵切：Service 接口返回 `error`，handler 走 `failDomain`；
- 过渡规则与完成定义已写进 [architecture.md](../architecture.md)：未迁模块继续返回
  `*errcode.Error`，两者共存。

剩余 user / admin / auth 三个模块。它们的错误面比 todo 复杂：出现**同一业务码的文案变体**
（`ErrNotFound.WithMessage("err_user_not_found")`、
`ErrBadRequest.WithMessage("err_code_channel_unavailable")`），并且迁移完成后的收尾动作
（uuid 助手双轨、errcode 依赖清理）需要一个可执行的护栏。本 ADR 锁定这三件事。

现状三模块实际产生的 wire 错误（迁移必须逐一保真）：

| wire errcode | 业务码 | msgID | HTTP | 产生者 |
|---|---|---|---|---|
| ErrBadRequest | 20001 | err_bad_request | 400 | user/admin/auth |
| ErrNotFound | 30001 | err_not_found | 404 | user/admin |
| ErrAlreadyExists | 30002 | err_already_exists | 409 | auth |
| ErrLastAdmin | 30003 | err_last_admin | 409 | admin |
| ErrInvalidCredentials | 10004 | err_invalid_credentials | 401 | user/auth |
| ErrWrongPassword | 10008 | err_wrong_password | 401 | user |
| ErrSamePassword | 10009 | err_same_password | 400 | user |
| ErrAccountLocked | 10010 | err_account_locked | 429 | auth |
| ErrAccountDisabled | 10011 | err_account_disabled | 403 | auth |
| ErrCannotModifySelf | 10012 | err_cannot_modify_self | 400 | admin |
| ErrInvalidCode | 10005 | err_invalid_code | 400 | auth |
| ErrUnsupportedGrant | 10006 | err_unsupported_grant | 400 | auth |
| ErrInvalidToken | 10002 | err_invalid_token | 401 | auth |
| ErrNotFound + msg 覆盖 | 30001 | err_user_not_found | 404 | auth（验证码登录） |
| ErrBadRequest + msg 覆盖 | 20001 | err_code_channel_unavailable | 400 | auth（下发渠道未启用） |
| ErrTooManyRequests | 20003 | err_too_many_requests | 429 | auth |
| ErrInternal | 50001 | err_internal | 500 | user/admin/auth |

## 决策

1. **码粒度：一个领域码对应一个「领域条件」，与一个 wire 结果一一对应**

   现有 9 个通用码（invalid_argument / validation / unauthenticated / forbidden /
   not_found / already_exists / too_many_requests / unavailable / internal）之外，
   按上表新增 12 个：

   | 领域码 | wire 映射 |
   |---|---|
   | `CodeInvalidCredentials` | ErrInvalidCredentials |
   | `CodeWrongPassword` | ErrWrongPassword |
   | `CodeSamePassword` | ErrSamePassword |
   | `CodeAccountLocked` | ErrAccountLocked |
   | `CodeAccountDisabled` | ErrAccountDisabled |
   | `CodeCannotModifySelf` | ErrCannotModifySelf |
   | `CodeLastAdmin` | ErrLastAdmin |
   | `CodeInvalidCode` | ErrInvalidCode |
   | `CodeUnsupportedGrant` | ErrUnsupportedGrant |
   | `CodeInvalidToken` | ErrInvalidToken |
   | `CodeLoginUserNotFound` | ErrNotFound + msgID `err_user_not_found` |
   | `CodeChannelUnavailable` | ErrBadRequest + msgID `err_code_channel_unavailable` |

   两个文案变体不是「纯 i18n 差异」，而是独立的领域条件：`CodeLoginUserNotFound`
   只在「验证码已校验通过、归属已证明」后可达（防枚举语义，见 architecture.md 登录章节
   对 404/400 分码的说明）；`CodeChannelUnavailable` 表示部署未启用该下发渠道，
   与参数非法是不同归因。按领域条件命名，MsgID 仍只存在于 HTTP 适配层。

   两个变体的 `*errcode.Error` 以包级变量定义在 `internal/http/errors.go`
   （`WithMessage` 产物是适配层内部值，不扩进 `pkg/errcode` 的公共词汇表）。

2. **wire 兼容是不变量：迁移前后对外 JSON 的 code / message / HTTP status 逐一相同**

   锁定手段三层：

   - `errors_test.go` 的映射遍历：`domainerr.AllCodes` ↔ 期望 wire 值全量登记，
     漏配即红；两个变体额外断言 msgID 字段；
   - handler 级测试（`router_test.go` 等）断言响应 `code` 与 HTTP status——这些断言
     **不改动**，即迁移的回归证据；
   - 超时改写 503 与 i18n 翻译仍只在 `resp.Fail` 一处，service 不感知。

3. **迁移顺序：user → admin → auth，一个模块一个提交**

   按错误面规模升序；auth 变体最多、且内部有「错误码相等比较」改为 `IsCode` 的接缝
   （`loginWithPassword` 对 `ErrInvalidCredentials` 的判定），放最后单独回归。
   每个模块的完成定义沿用 architecture.md：Service 接口不再出现 `*errcode.Error`；
   handler 不再透传 service 错误（走 `failDomain`）；模块测试改用 `domainerr.IsCode`；
   该模块用到的 Code 同步进 `AllCodes` + 映射 + 映射测试。

4. **收尾清理（全部模块完成后，随最后一个提交）**

   - 删除 `baseservice.ParseUUID` / `ParseUUIDPair`（errcode 变体），只保留
     `ParseUUIDError` / `ParseUUIDPairError`；调用点全部收敛；
   - `pkg/errcode` 只保留 HTTP 适配层（handler / middleware）仍在使用的条目；
   - [architecture.md](../architecture.md) 的双轨段落改为既成事实描述。

5. **执行护栏：depguard 禁止 service 层导入 errcode**

   完成定义靠人盯会漂移。在 golangci-lint（v2）启用 `depguard`，规则：
   `backend/internal/service/**`（含 `_test.go`）禁止导入 `backend/pkg/errcode`。
   服务测试断言用 `domainerr.IsCode`；wire 级断言留在 HTTP 层测试。
   护栏随 auth 迁移的收尾提交启用——此时存量违规为零，规则即刻生效。

6. **日志职责不变**

   service 在源头 `LogInternal`（带 user_id/target 等业务字段）；`failDomain` 只对 5xx
   补一条带 `request_id` 的兜底日志，非 5xx 不重复记录。`domainerr.Msg` 仅用于日志。

## 验收门禁

- 单测：`go test ./...`（含 `-race`），映射遍历覆盖全部 `AllCodes`；
- 每个模块提交内：该模块既有单测只改断言形式（`IsCode`），不改语义；handler 级
  wire 断言零改动；
- 收尾提交：`go vet -tags=integration`、golangci-lint 双 tag 模式 0 issues
  （含新 depguard 规则），本机 PG16 全量 conformance；
- CI 六 job 全绿（lint 覆盖 depguard）。

## 后果

- 三模块 Service 接口签名从 `*errcode.Error` 改为 `error`；调用点（handler、fake、
  单测）随编译错误全量收敛，行为不变。
- `domainerr` 词汇表从 9 个码扩到 21 个；每码有唯一 wire 映射与测试登记，新增 Code
  的漏配路径保持「红测试 + 500 兜底」。
- `pkg/errcode` 成为纯 HTTP 适配层词汇：业务模块迁完后，service 层对它的依赖由
  depguard 硬性禁止。
- 无 schema/迁移/配置变更；响应结构与 OpenAPI 不变。

## 备选与否决理由

- **通用 Code + 字符串 Detail 字段表达变体**：映射变成开放集合，`AllCodes` 遍历
  无法穷尽，漏配重新退化为静默 500；Detail 本身又是未类型化的第二套码。
- **domainerr.Error 携带 MsgID**：把 i18n 词汇塞回领域层，正是 P2-1 要解耦的对象。
- **Service 接口返回 `*domainerr.Error` 具体类型**：接口绑定实现包，且 nil 判断
  更易踩 typed-nil；`error` + `CodeOf`（errors.As）足够。
- **三模块一次性迁移单提交**：auth 的变体与内部比较最多，与 user/admin 混在一起
  会让回归定位变粗；一模块一提交与项目的评审粒度一致。
- **保留 ParseUUID 的 errcode 变体**：双轨永久化，errcode 依赖无法被 depguard 禁掉，
  「全部完成」的定义形同虚设。
- **不启用 depguard，仅靠评审**：架构约束一旦只存在于文档，下一次「顺手加一个
  errcode」就会把它侵蚀掉；linter 是零成本的可执行约束。
