package oauth

import (
	"net/http"
	"time"
)

const defaultHTTPTimeout = 10 * time.Second

// ProviderOption 配置内置 OAuth Provider 的可选依赖（如带脱敏追踪的 HTTP Transport）。
type ProviderOption func(*providerOptions)

type providerOptions struct {
	transport http.RoundTripper
}

// WithHTTPTransport 为 OAuth Provider 注入自定义 http.RoundTripper（通常用于 OTel 出站追踪或测试）。
// 传入 nil 时忽略并保留默认 transport；Provider 自身的请求超时与错误脱敏保持生效。
// 禁止跟随第三方 OAuth 端点的 3xx 重定向：tokeninfo/userinfo/JWKS 不应跳转到外部站点并把含 token 的 URL 或异常 Location 暴露到跳转链路。
func WithHTTPTransport(rt http.RoundTripper) ProviderOption {
	return func(o *providerOptions) {
		if rt != nil {
			o.transport = rt
		}
	}
}

func newHTTPClient(opts ...ProviderOption) *http.Client {
	var cfg providerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &http.Client{
		Timeout:   defaultHTTPTimeout,
		Transport: cfg.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
