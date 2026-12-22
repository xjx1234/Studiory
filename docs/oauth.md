# 第三方 OAuth 登录

脚手架通过 `internal/oauth` 包抽象各平台 token 校验，业务层（`auth service`）只依赖 `oauth.Verifier` 接口。

## 核心概念

| 类型 | 说明 |
|------|------|
| `Provider` | 单个平台实现（微信 / Apple / Google），负责远程校验 token 并返回 `Identity` |
| `Verifier` | 对外统一入口，业务层注入 |
| `Router` | 按 `provider` 路由到对应 `Provider`；`dev_mode=true` 时允许仅传 `open_id` 跳过远程校验 |
| `Identity` | 校验结果：`open_id`、可选 `nickname` / `email` / `avatar` |

## 登录流程

```
客户端                          auth service                    oauth.Router
  │ POST /auth/login (grant_type=oauth)                              │
  │ provider + access_token/id_token  ──►  loginWithOAuth()          │
  │                                      resolveOAuthIdentity() ──► Verify()
  │                                                                   │
  │                                      ◄── Identity{OpenID,...} ◄──┘
  │                                      查/建 user_oauth 绑定 → 签发 JWT
```

1. 客户端携带 `grant_type=oauth` 与平台凭证调用 `POST /api/v1/auth/login`
2. `Router.Verify` 按平台校验 token（或 dev 模式直传 `open_id`）
3. 用解析出的 `open_id` 查 `user_oauth` 绑定；首次登录自动建用户并绑定
4. 签发 access / refresh token

## 各平台凭证约定

| 平台 | 生产环境请求字段 | 校验方式 |
|------|------------------|----------|
| wechat | `access_token` + `open_id` | 调用微信 `sns/userinfo`，仅接受 HTTP 200 且响应中的 `openid` 匹配 |
| google | `id_token` 或 `access_token` | 调用 Google `tokeninfo`，**强制校验 `aud`**（`client_id` 为空返回 `ErrNotConfigured`） |
| apple | `id_token` | 拉取 Apple JWKS（仅接受 HTTP 200）验签 + 严格校验 `iss`/`aud`（字符串或单元素数组）+ 强制 `exp` |
| 开发模式 | 仅 `open_id`（`oauth.dev_mode=true`） | 跳过远程 API |

### 开发模式示例

```json
POST /api/v1/auth/login
{
  "grant_type": "oauth",
  "provider": "wechat",
  "open_id": "wx_openid_dev_001"
}
```

### 生产模式示例（Google）

```json
POST /api/v1/auth/login
{
  "grant_type": "oauth",
  "provider": "google",
  "id_token": "<Google Sign-In 返回的 JWT>"
}
```

## 内置实现

| Provider | 文件 | 说明 |
|----------|------|------|
| Wechat | `internal/oauth/wechat.go` | `sns/userinfo` 校验 |
| Google | `internal/oauth/google.go` | `oauth2.googleapis.com/tokeninfo` |
| Apple | `internal/oauth/apple.go` | 拉取 Apple JWKS 验签 `id_token` |

## 配置

`config/base.yaml`：

```yaml
oauth:
  dev_mode: true
  providers:
    - wechat
    - apple
    - google
  wechat:
    app_id: ""
  apple:
    client_id: ""       # Sign in with Apple Services ID
  google:
    client_id: ""       # 校验 id_token 的 aud
```

> Wechat Provider 只实现 `access_token + open_id` 校验，**不支持 code→token 换票**；
> 早期的 `wechat.app_secret` 预留键已移除——保留零消费的键只会让生产误以为填了即生效。
> 需要 code 流程时自行实现 Provider 扩展并新增自己的配置键。

环境变量：`OAUTH_DEV_MODE`、`OAUTH_WECHAT_APP_ID`、`OAUTH_APPLE_CLIENT_ID`、`OAUTH_GOOGLE_CLIENT_ID` 等。

生产环境 `config.Validate()` 会拒绝 `oauth.dev_mode=true`。

## 装配位置

`internal/app/app.go` 的 `buildOAuthVerifier()`：

```go
providers := []oauth.Provider{
    oauth.NewWechatProvider(
        oauth.WechatConfig{AppID: cfg.OAuthWechatAppID},
        oauth.WithHTTPTransport(tel.OAuthHTTPTransport(oauth.ProviderWechat, nil)),
    ),
    oauth.NewAppleProvider(
        oauth.AppleConfig{ClientID: cfg.OAuthAppleClientID},
        oauth.WithHTTPTransport(tel.OAuthHTTPTransport(oauth.ProviderApple, nil)),
    ),
    oauth.NewGoogleProvider(
        oauth.GoogleConfig{ClientID: cfg.OAuthGoogleClientID},
        oauth.WithHTTPTransport(tel.OAuthHTTPTransport(oauth.ProviderGoogle, nil)),
    ),
}
return oauth.NewRouter(logger, cfg.OAuthDevMode, providers...)
```

## 接入新平台

1. 在 `internal/oauth/` 新增 `xxx.go`，实现 `Provider` 接口
2. 在 `buildOAuthVerifier` 中 `append` 新 Provider
3. 在 `config` / `oauth.providers` / HTTP `LoginReq` 的 `oneof` 中注册平台名
4. 补充单元测试（推荐用 `httptest` mock 远程 API）

## 安全说明

- **dev_mode 仅用于本地联调**，生产必须关闭并由各 Provider 校验真实 token
- **生产环境凭据强制校验**：`config.Validate()` 在生产模式下要求每个启用的 provider 都必须配置对应凭据（`google.client_id`、`apple.client_id`、`wechat.app_id`），否则启动失败
- Apple / Google Provider 未配置 `client_id` 时返回 `ErrNotConfigured`
- Apple Provider 要求 `aud` 只包含配置的 `client_id`（兼容字符串和单元素数组），并拒绝受众不匹配、含额外受众、缺失或已过 `exp` 的令牌
- Apple JWKS 只接受 HTTP 200，响应上限为 1 MiB。网络错误、非 200、响应无法解析或没有可用签名密钥时，登录返回 `500 / 50001`，不回显上游正文。
- 同一份 JWKS 中，能解析的签名密钥仍可用于本次验签；若目标 `kid` 的 RSA 参数缺失、无效或该标识重复，返回 `500 / 50001`。有可用密钥但没有目标 `kid`，或验签失败，返回 `401 / 10002`。
- Apple JWKS 的并发刷新由 singleflight 合并，每次实际外呼只计一次。完整刷新成功后替换缓存、清零退避；此后 1 分钟内未知 `kid` 直接返回 `401 / 10002`，不再请求 Apple。
- 拉取失败或密钥集合部分损坏时，保留上次完整缓存。每个实例独立退避，连续失败依次等待 **1、2、4、8、16、30 秒**，之后每次最多 30 秒。到期后由下一个未命中缓存的请求触发刷新，不在后台重试。调用方取消或自身请求超时不累计失败；Apple HTTP 客户端自身超时会累计。
- 退避期间，已缓存的密钥和本轮部分响应中的有效密钥仍可验签；无法取得可用密钥时不外呼，按上游故障返回 `500 / 50001`。用户令牌过期、验签失败等仍返回 `401 / 10002`，不延长退避。
- Google Provider **强制校验 `aud`**：`client_id` 为空时拒绝（不再跳过），响应中 `aud` 缺失或不匹配也拒绝
- **外呼追踪与失败日志脱敏优先**：通过 `telemetry.OAuthHTTPTransport`（不接入会记录 `url.full` 的 `otelhttp`）生成仅含 provider、耗时、method、host/path、状态码的 client span；同时 `RoundTripper` 与 `internal/oauth` 共用 `internal/outbounderr` 对 `*url.Error` 剥离 query/fragment/userinfo 并用固定安全分类替代底层原文（包括重定向 `Location` 解析错误）；span 的错误事件和状态仅记录分类，Google、微信的返回错误也不拼接上游错误描述
- token 无效统一映射为 `10002 err_invalid_token`
- 首次 OAuth 登录自动创建 `role=user` 账号，昵称优先使用平台返回的 `nickname`
