package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"backend/internal/outbounderr"
)

//nolint:gosec // G101 误报：这是 Google 公开的 tokeninfo 接口地址，不是密钥。
const googleTokenInfoURL = "https://oauth2.googleapis.com/tokeninfo"

// GoogleConfig Google OAuth 客户端配置。
type GoogleConfig struct {
	ClientID string // 必须配置，用于校验 token 的 aud 字段
}

// GoogleProvider 通过 Google tokeninfo 接口校验 id_token 或 access_token。
type GoogleProvider struct {
	cfg          GoogleConfig
	client       *http.Client
	tokenInfoURL string // 测试用覆盖；为空则使用默认生产地址
}

func NewGoogleProvider(cfg GoogleConfig, opts ...ProviderOption) *GoogleProvider {
	return &GoogleProvider{
		cfg:    cfg,
		client: newHTTPClient(opts...),
	}
}

func (p *GoogleProvider) Name() string { return ProviderGoogle }

func (p *GoogleProvider) Verify(ctx context.Context, req VerifyRequest) (*Identity, error) {
	token := strings.TrimSpace(req.IDToken)
	param := "id_token"
	if token == "" {
		token = strings.TrimSpace(req.AccessToken)
		param = "access_token"
	}
	if token == "" {
		return nil, fmt.Errorf("%w: google requires id_token or access_token", ErrInvalidToken)
	}

	q := url.Values{}
	q.Set(param, token)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.tokenInfoEndpoint()+"?"+q.Encode(), nil)
	if err != nil {
		return nil, outbounderr.Sanitize(err)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, outbounderr.Sanitize(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: google tokeninfo status %d", ErrInvalidToken, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, outbounderr.Sanitize(err)
	}

	var payload struct {
		Sub     string `json:"sub"`
		Aud     string `json:"aud"`
		Email   string `json:"email"`
		Name    string `json:"name"`
		Picture string `json:"picture"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: malformed google tokeninfo response", ErrInvalidToken)
	}
	if payload.Error != "" || payload.Sub == "" {
		return nil, fmt.Errorf("%w: google tokeninfo rejected credential or returned no subject", ErrInvalidToken)
	}

	clientID := strings.TrimSpace(p.cfg.ClientID)
	if clientID == "" {
		return nil, fmt.Errorf("%w: google client_id", ErrNotConfigured)
	}
	if payload.Aud == "" || payload.Aud != clientID {
		return nil, fmt.Errorf("%w: google aud mismatch", ErrInvalidToken)
	}

	return &Identity{
		OpenID:   payload.Sub,
		Email:    payload.Email,
		Nickname: payload.Name,
		Avatar:   payload.Picture,
	}, nil
}

func (p *GoogleProvider) tokenInfoEndpoint() string {
	if p.tokenInfoURL != "" {
		return p.tokenInfoURL
	}
	return googleTokenInfoURL
}
