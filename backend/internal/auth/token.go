package auth

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// DefaultKeyID 在未显式配置密钥映射、使用单 secret 构造 TokenIssuer 时作为默认 kid。
const DefaultKeyID = "default"

var (
	// ErrInvalidKeySet 表示密钥环配置无效（如空密钥表、active_kid 不存在或包含空密钥）。
	ErrInvalidKeySet = errors.New("auth: invalid jwt key set")
	// ErrUnknownKeyID 表示 token header 中的 kid 不被当前密钥环识别。
	ErrUnknownKeyID = errors.New("auth: unknown jwt kid")
)

// Claims 是 JWT 的自定义载荷。
type Claims struct {
	UserID    string `json:"uid"`
	Role      string `json:"role"`
	SessionID string `json:"sid,omitempty"` // 会话 ID，用于多/单设备 session 校验
	jwt.RegisteredClaims
}

// TokenPair 包含 Access Token 和 Refresh Token。
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"` // Access Token 有效秒数
}

// TokenIssuer 负责 JWT 签发与解析，通过依赖注入传入各层。
// 支持多密钥验签与按 activeKID 轮换签发：
//   - 签发时固定使用 activeKID 对应的密钥，并在 JWT header 写入 kid；
//   - 验签时若 token header 含 kid，只查对应密钥（未知 kid 直接拒绝）；
//     若兼容旧版无 kid token，仅回退 legacySecret（当配置了历史单密钥兼容或单密钥模式时）。
type TokenIssuer struct {
	activeKID       string
	keys            map[string][]byte
	legacySecret    []byte // 兼容轮换前签发的无 kid 旧 token；显式配置多密钥且未保留 legacy 时为空
	accessTokenTTL  time.Duration
	refreshTokenTTL time.Duration
}

// NewTokenIssuer 创建单密钥模式的 TokenIssuer（默认 kid 为 DefaultKeyID，并兼容无 kid 历史 token）。
func NewTokenIssuer(secret string, accessTTL, refreshTTL time.Duration) *TokenIssuer {
	key := []byte(secret)
	return &TokenIssuer{
		activeKID:       DefaultKeyID,
		keys:            map[string][]byte{DefaultKeyID: append([]byte(nil), key...)},
		legacySecret:    append([]byte(nil), key...),
		accessTokenTTL:  accessTTL,
		refreshTokenTTL: refreshTTL,
	}
}

// NewTokenIssuerWithKeys 创建支持 kid 密钥轮换的 TokenIssuer。
//   - activeKID 必须存在于 keys 中，所有新签发的 token 都使用该 key 并在 header 写入 kid；
//   - keys 中其余密钥继续参与验签，实现零停机平滑轮换；
//   - legacySecret 可选：用于兼容轮换前尚未携带 kid header 的历史 token（留空则拒绝无 kid token）。
func NewTokenIssuerWithKeys(activeKID string, keys map[string]string, legacySecret string, accessTTL, refreshTTL time.Duration) (*TokenIssuer, error) {
	activeKID = strings.TrimSpace(activeKID)
	if activeKID == "" {
		return nil, fmt.Errorf("%w: active_kid is required", ErrInvalidKeySet)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: keys map is empty", ErrInvalidKeySet)
	}

	copied := make(map[string][]byte, len(keys))
	for rawKID, secret := range keys {
		kid := strings.TrimSpace(rawKID)
		if kid == "" {
			return nil, fmt.Errorf("%w: empty kid in keys map", ErrInvalidKeySet)
		}
		if secret == "" {
			return nil, fmt.Errorf("%w: empty secret for kid %q", ErrInvalidKeySet, kid)
		}
		if _, dup := copied[kid]; dup {
			return nil, fmt.Errorf("%w: duplicate kid %q after trimming whitespace", ErrInvalidKeySet, kid)
		}
		copied[kid] = []byte(secret)
	}
	if _, ok := copied[activeKID]; !ok {
		return nil, fmt.Errorf("%w: active_kid %q not found in keys", ErrInvalidKeySet, activeKID)
	}

	return &TokenIssuer{
		activeKID:       activeKID,
		keys:            copied,
		legacySecret:    []byte(legacySecret),
		accessTokenTTL:  accessTTL,
		refreshTokenTTL: refreshTTL,
	}, nil
}

// ActiveKeyID 返回当前用于签发新 token 的 kid。
func (t *TokenIssuer) ActiveKeyID() string {
	return t.activeKID
}

// AccessTokenTTL 返回 Access Token 有效期。
func (t *TokenIssuer) AccessTokenTTL() time.Duration {
	return t.accessTokenTTL
}

// RefreshTokenTTL 返回 Refresh Token 有效期。
func (t *TokenIssuer) RefreshTokenTTL() time.Duration {
	return t.refreshTokenTTL
}

// IssueTokenPair 为指定用户颁发一对 Access + Refresh Token。
// sessionID 标识本次登录会话，用于多/单设备控制。
func (t *TokenIssuer) IssueTokenPair(userID, role, sessionID string) (*TokenPair, error) {
	signingKey := t.keys[t.activeKID]
	access, err := signTokenWithKID(userID, role, sessionID, "access", t.accessTokenTTL, t.activeKID, signingKey)
	if err != nil {
		return nil, err
	}

	refresh, err := signTokenWithKID(userID, role, sessionID, "refresh", t.refreshTokenTTL, t.activeKID, signingKey)
	if err != nil {
		return nil, err
	}

	return &TokenPair{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresIn:    int64(t.accessTokenTTL.Seconds()),
	}, nil
}

// ParseAccessToken 解析并校验 Access Token。
func (t *TokenIssuer) ParseAccessToken(tokenStr string) (*Claims, error) {
	return t.parseToken(tokenStr, "access")
}

// ParseRefreshToken 解析并校验 Refresh Token。
func (t *TokenIssuer) ParseRefreshToken(tokenStr string) (*Claims, error) {
	return t.parseToken(tokenStr, "refresh")
}

func signToken(userID, role, sessionID, tokenType string, ttl time.Duration, secret []byte) (string, error) {
	return signTokenWithKID(userID, role, sessionID, tokenType, ttl, DefaultKeyID, secret)
}

func signTokenWithKID(userID, role, sessionID, tokenType string, ttl time.Duration, kid string, secret []byte) (string, error) {
	now := time.Now()
	claims := &Claims{
		UserID:    userID,
		Role:      role,
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			// jti 是令牌唯一性的唯一来源：payload 其余字段（sub/aud/iat/exp）在同一秒内完全相同，
			// 而 NumericDate 按秒截断、HS256 又是确定性签名，没有 jti 就会签出逐字节相同的票。
			// 对刷新流程是硬故障：Refresh 先把旧 refresh token 写入黑名单再签新票，新票若与旧票相同，
			// 它就已是「已消费」状态，客户端下次刷新会被判重放并吊销整个会话。
			ID:        uuid.NewString(),
			Subject:   userID,
			Audience:  jwt.ClaimStrings{tokenType},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	return token.SignedString(secret)
}

func (t *TokenIssuer) keyForToken(token *jwt.Token) (any, error) {
	if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
		return nil, errors.New("非预期的签名算法")
	}

	if rawKID, hasKID := token.Header["kid"]; hasKID {
		kid, ok := rawKID.(string)
		if !ok || strings.TrimSpace(kid) == "" {
			return nil, fmt.Errorf("%w: invalid kid header", ErrUnknownKeyID)
		}
		key, exists := t.keys[kid]
		if !exists {
			return nil, fmt.Errorf("%w: %s", ErrUnknownKeyID, kid)
		}
		return key, nil
	}

	if len(t.legacySecret) > 0 {
		return t.legacySecret, nil
	}
	return nil, fmt.Errorf("%w: missing kid header", ErrUnknownKeyID)
}

func (t *TokenIssuer) parseToken(tokenStr, expectedType string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &Claims{}, t.keyForToken)
	if err != nil {
		return nil, err
	}

	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, errors.New("token 无效")
	}

	for _, aud := range claims.Audience {
		if aud == expectedType {
			return claims, nil
		}
	}
	return nil, errors.New("token 类型不匹配")
}
