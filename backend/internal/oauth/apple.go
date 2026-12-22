package oauth

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"backend/internal/outbounderr"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"
)

const appleJWKSURL = "https://appleid.apple.com/auth/keys"

const (
	jwksRefreshMinInterval = time.Minute // 完整刷新后的未知 kid 节流
	jwksRetryBaseDelay     = time.Second
	jwksRetryMaxDelay      = 30 * time.Second
)

// AppleConfig Sign in with Apple 配置。
type AppleConfig struct {
	ClientID string // 应用的 Services ID / Bundle ID，用于校验 id_token 的 aud
}

// AppleProvider 通过 Apple JWKS 校验 id_token 并解析 sub 作为 open_id。
type AppleProvider struct {
	cfg     AppleConfig
	client  *http.Client
	jwksURL string // 测试用覆盖；为空则使用默认生产地址

	jwksMu      sync.RWMutex
	jwks        map[string]*rsa.PublicKey
	lastRefresh time.Time // 最近一次成功刷新时间，配合 jwksRefreshMinInterval 节流
	retryDelay  time.Duration
	retryAfter  time.Time
	partial     *appleJWKS // 仅在当前退避窗口复用部分响应中的有效密钥，不替换完整缓存

	sf singleflight.Group // 合并并发刷新，同一时刻只有一个 goroutine 请求 Apple
}

func NewAppleProvider(cfg AppleConfig, opts ...ProviderOption) *AppleProvider {
	return &AppleProvider{
		cfg:    cfg,
		client: newHTTPClient(opts...),
		jwks:   make(map[string]*rsa.PublicKey),
	}
}

func (p *AppleProvider) Name() string { return ProviderApple }

func (p *AppleProvider) Verify(ctx context.Context, req VerifyRequest) (*Identity, error) {
	idToken := strings.TrimSpace(req.IDToken)
	if idToken == "" {
		return nil, fmt.Errorf("%w: apple requires id_token", ErrInvalidToken)
	}

	clientID := strings.TrimSpace(p.cfg.ClientID)
	if clientID == "" {
		return nil, fmt.Errorf("%w: apple client_id", ErrNotConfigured)
	}

	token, err := jwt.Parse(idToken, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodRS256.Alg() {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, fmt.Errorf("missing kid in token header")
		}
		return p.publicKey(ctx, kid)
	},
		jwt.WithIssuer("https://appleid.apple.com"),
		jwt.WithAudience(clientID),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		// JWKS 网络、非 200 或解析失败属于上游可用性故障，透传脱敏后的原始错误供上层记内部错误并返回 5xx；
		// 仅将令牌本身校验失败（签名、alg、kid、iss/aud/exp 等）映射为 ErrInvalidToken。
		var fetchErr *jwksFetchError
		if errors.As(err, &fetchErr) {
			return nil, fetchErr.err
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if !token.Valid {
		return nil, ErrInvalidToken
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, ErrInvalidToken
	}
	// WithAudience 只要求 clientID 出现在 aud 中。这里只信任配置的唯一受众，
	// 因此允许字符串或单元素数组，但不接受包含其他受众的数组。
	audience, err := claims.GetAudience()
	if err != nil || len(audience) != 1 {
		return nil, fmt.Errorf("%w: apple requires exactly one audience", ErrInvalidToken)
	}

	sub, _ := claims["sub"].(string)
	if sub == "" {
		return nil, ErrInvalidToken
	}

	email, _ := claims["email"].(string)
	return &Identity{
		OpenID: sub,
		Email:  email,
	}, nil
}

func (p *AppleProvider) publicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	p.jwksMu.RLock()
	key, ok := p.jwks[kid]
	throttled := time.Since(p.lastRefresh) < jwksRefreshMinInterval
	p.jwksMu.RUnlock()
	if ok {
		return key, nil
	}

	// 距上次成功刷新不足最小间隔：kid 仍未命中直接视为无效，不再请求远程
	if throttled {
		return nil, fmt.Errorf("kid %s not found in apple jwks", kid)
	}
	if err := ctx.Err(); err != nil {
		return nil, &jwksFetchError{err: err}
	}

	// 并发请求可能查询不同的 kid，只共享拉取结果，不共享某个 kid 的判定。
	result, err, _ := p.sf.Do("jwks-refresh", func() (any, error) {
		return p.refreshJWKS(ctx)
	})
	if err != nil {
		return nil, &jwksFetchError{err: err}
	}

	set := result.(*appleJWKS)
	if set.invalid[kid] {
		return nil, &jwksFetchError{err: errMalformedAppleKey}
	}
	key, ok = set.keys[kid]
	if !ok {
		if set.backingOff {
			return nil, &jwksFetchError{err: errJWKSBackoff}
		}
		return nil, fmt.Errorf("kid %s not found in apple jwks", kid)
	}
	return key, nil
}

// 解析后只读；含异常密钥的结果不能替换完整缓存，也不能启动成功刷新后的节流。
type appleJWKS struct {
	keys       map[string]*rsa.PublicKey
	invalid    map[string]bool
	backingOff bool // 退避期内只复用已知结果，未命中不能判成 401
}

var (
	errMalformedAppleKey = errors.New("malformed apple jwks signing key")
	errJWKSBackoff       = errors.New("apple jwks refresh temporarily unavailable")
)

// 只在 singleflight 内检查退避并记账：并发等待者共享结果，每次实际外呼只更新一次。
func (p *AppleProvider) refreshJWKS(ctx context.Context) (*appleJWKS, error) {
	p.jwksMu.RLock()
	now := time.Now()
	// 调用方读缓存和进入 singleflight 之间，另一轮刷新可能刚结束。
	if now.Sub(p.lastRefresh) < jwksRefreshMinInterval {
		set := &appleJWKS{keys: p.jwks}
		p.jwksMu.RUnlock()
		return set, nil
	}
	if now.Before(p.retryAfter) {
		partial := p.partial
		p.jwksMu.RUnlock()
		if partial == nil {
			return nil, errJWKSBackoff
		}
		return &appleJWKS{keys: partial.keys, invalid: partial.invalid, backingOff: true}, nil
	}
	p.jwksMu.RUnlock()

	set, err := p.fetchJWKS(ctx)
	// 调用方取消或耗尽自身预算不计入上游故障；HTTP 客户端自身超时仍需退避。
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	p.jwksMu.Lock()
	defer p.jwksMu.Unlock()
	if err != nil || len(set.invalid) != 0 {
		p.retryDelay = min(jwksRetryMaxDelay, max(jwksRetryBaseDelay, 2*p.retryDelay))
		p.retryAfter = time.Now().Add(p.retryDelay)
		p.partial = set
		return set, err
	}
	p.jwks = set.keys
	p.lastRefresh = time.Now()
	p.retryDelay = 0
	p.retryAfter = time.Time{}
	p.partial = nil
	return set, nil
}

func (p *AppleProvider) fetchJWKS(ctx context.Context) (*appleJWKS, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.jwksEndpoint(), nil)
	if err != nil {
		return nil, outbounderr.Sanitize(err)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, outbounderr.Sanitize(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("apple jwks status %d", resp.StatusCode)
	}

	const maxJWKSSize = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSSize+1))
	if err != nil {
		return nil, outbounderr.Sanitize(err)
	}
	if len(body) > maxJWKSSize {
		return nil, errors.New("apple jwks response too large")
	}

	return parseAppleJWKS(body)
}

func parseAppleJWKS(body []byte) (*appleJWKS, error) {
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, errors.New("malformed apple jwks response")
	}

	set := &appleJWKS{
		keys:    make(map[string]*rsa.PublicKey, len(jwks.Keys)),
		invalid: make(map[string]bool),
	}
	for _, k := range jwks.Keys {
		if (k.Kty != "" && k.Kty != "RSA") || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		if strings.TrimSpace(k.Kid) == "" {
			return nil, errMalformedAppleKey
		}
		// 重复 kid 不能靠条目顺序决定使用哪把密钥。
		if k.Kty == "" || set.invalid[k.Kid] || set.keys[k.Kid] != nil {
			delete(set.keys, k.Kid)
			set.invalid[k.Kid] = true
			continue
		}
		pub, err := rsaPublicKeyFromModExp(k.N, k.E)
		if err != nil {
			set.invalid[k.Kid] = true
			continue
		}
		set.keys[k.Kid] = pub
	}
	if len(set.keys) == 0 {
		return nil, errors.New("no usable keys in apple jwks")
	}
	return set, nil
}

func (p *AppleProvider) jwksEndpoint() string {
	if p.jwksURL != "" {
		return p.jwksURL
	}
	return appleJWKSURL
}

func rsaPublicKeyFromModExp(nB64, eB64 string) (*rsa.PublicKey, error) {
	// JWK 的 n、e 都是必填的无符号整数，不接受空值、前导零或默认指数。
	enc := base64.RawURLEncoding.Strict()
	nBytes, err := enc.DecodeString(nB64)
	if err != nil || len(nBytes) == 0 || nBytes[0] == 0 {
		return nil, errMalformedAppleKey
	}
	n := new(big.Int).SetBytes(nBytes)
	if n.BitLen() < 2048 || n.Bit(0) == 0 {
		return nil, errMalformedAppleKey
	}

	// 先限制字节数，再转换为 int，避免超长指数移位溢出。
	eBytes, err := enc.DecodeString(eB64)
	if err != nil || len(eBytes) == 0 || len(eBytes) > 4 || eBytes[0] == 0 {
		return nil, errMalformedAppleKey
	}
	e := new(big.Int).SetBytes(eBytes).Int64()
	if e < 3 || e > 1<<31-1 || e%2 == 0 {
		return nil, errMalformedAppleKey
	}
	return &rsa.PublicKey{N: n, E: int(e)}, nil
}

// jwksFetchError 标记来自 Apple JWKS 远程拉取/解析的上游故障，便于从 jwt.Parse 返回链中与用户令牌错误区分。
type jwksFetchError struct {
	err error
}

func (e *jwksFetchError) Error() string { return e.err.Error() }
func (e *jwksFetchError) Unwrap() error { return e.err }
