package auth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	gooauth2 "github.com/go-oauth2/oauth2/v4"
	oautherrors "github.com/go-oauth2/oauth2/v4/errors"
	"github.com/go-oauth2/oauth2/v4/manage"
)

const (
	oauthResourceExtension           = "resource"
	oauthRefreshSourceGenExtension   = "refresh_source_generation"
	oauthRefreshGraceLoggedExtension = "refresh_grace_logged"
)

// NewOAuthManager 使用 go-oauth2 自带的 Manager 承担授权码签发、PKCE 校验、
// Access Token 签发、Refresh Token 轮换和 TokenStore 生命周期。AgentDock 只保留
// 动态客户端注册、MCP resource 约束以及持久化安全策略。
func NewOAuthManager(
	store *OAuthStore,
	signingKey string,
	accessTTLSeconds int64,
	refreshTTL time.Duration,
) *manage.Manager {
	store.configureOAuthFramework(signingKey, accessTTLSeconds, refreshTTL)
	accessTTL := oauthFrameworkTTL(accessTTLSeconds)

	manager := manage.NewDefaultManager()
	manager.MapClientStorage(oauthClientStore{store: store})
	manager.MapTokenStorage(store)
	manager.MapAuthorizeGenerate(oauthAuthorizeGenerator{})
	manager.MapAccessGenerate(oauthAccessGenerator{store: store})
	manager.SetAuthorizeCodeExp(5 * time.Minute)
	manager.SetAuthorizeCodeTokenCfg(&manage.Config{
		AccessTokenExp:    accessTTL,
		RefreshTokenExp:   refreshTTL,
		IsGenerateRefresh: true,
	})
	manager.SetRefreshTokenCfg(&manage.RefreshingConfig{
		AccessTokenExp:     accessTTL,
		RefreshTokenExp:    refreshTTL,
		IsGenerateRefresh:  true,
		IsResetRefreshTime: true,
		IsRemoveAccess:     false,
		IsRemoveRefreshing: false,
	})
	manager.SetValidateURIHandler(func(clientID, redirectURI string) error {
		if !store.ValidateClientRedirect(clientID, redirectURI) {
			return oautherrors.ErrInvalidAuthorizeCode
		}
		return nil
	})
	manager.SetExtractExtensionHandler(func(request *gooauth2.TokenGenerateRequest, info gooauth2.ExtendableTokenInfo) {
		if request == nil || request.Request == nil || request.Request.FormValue("grant_type") != "" {
			return
		}
		resource := strings.TrimSpace(request.Request.FormValue("resource"))
		info.SetExtension(url.Values{oauthResourceExtension: []string{resource}})
	})
	return manager
}

// go-oauth2 使用 time.Duration 表示令牌寿命，超出约 292 年后会溢出。
// 对更长的配置返回 0，利用框架的“不自动过期”语义；精确到期时间仍由 OAuthStore 校验。
func oauthFrameworkTTL(seconds int64) time.Duration {
	const maxDurationSeconds = int64((1<<63 - 1) / time.Second)
	if seconds <= 0 || seconds > maxDurationSeconds {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

type oauthClientStore struct {
	store *OAuthStore
}

func (s oauthClientStore) GetByID(_ context.Context, clientID string) (gooauth2.ClientInfo, error) {
	_, ok := s.store.ClientRegistration(clientID)
	if !ok {
		return nil, oautherrors.ErrInvalidClient
	}
	return oauthClient{id: strings.TrimSpace(clientID)}, nil
}

type oauthClient struct {
	id string
}

func (c oauthClient) GetID() string     { return c.id }
func (c oauthClient) GetSecret() string { return "" }
func (c oauthClient) GetDomain() string { return c.id }
func (c oauthClient) IsPublic() bool    { return true }
func (c oauthClient) GetUserID() string { return "" }

type oauthAuthorizeGenerator struct{}

func (oauthAuthorizeGenerator) Token(_ context.Context, data *gooauth2.GenerateBasic) (string, error) {
	if data == nil || data.TokenInfo == nil {
		return "", errors.New("OAuth authorization token data is missing")
	}
	grantID, err := RandomToken(24)
	if err != nil {
		return "", fmt.Errorf("generate OAuth grant ID: %w", err)
	}
	code, err := RandomToken(32)
	if err != nil {
		return "", fmt.Errorf("generate OAuth authorization code: %w", err)
	}
	data.TokenInfo.SetUserID(grantID)
	return code, nil
}

type oauthAccessGenerator struct {
	store *OAuthStore
}

func (g oauthAccessGenerator) Token(_ context.Context, data *gooauth2.GenerateBasic, generateRefresh bool) (string, string, error) {
	if data == nil || data.TokenInfo == nil || data.Client == nil {
		return "", "", errors.New("OAuth access token data is missing")
	}
	access, err := RandomToken(32)
	if err != nil {
		return "", "", fmt.Errorf("generate OAuth access token: %w", err)
	}
	if !generateRefresh || !g.store.ClientAllowsGrant(data.Client.GetID(), gooauth2.Refreshing.String()) {
		return access, "", nil
	}

	generation := uint64(1)
	if previous := strings.TrimSpace(data.TokenInfo.GetRefresh()); previous != "" {
		claims, ok := g.store.verifyRefreshToken(previous)
		if !ok || claims.GrantID != data.TokenInfo.GetUserID() {
			return "", "", oautherrors.ErrInvalidRefreshToken
		}
		// 正常刷新从当前代推进到 CurrentGeneration+1；N-1 宽限重试同样推进到 CurrentGeneration+1，
		// 确保新签发的 refresh_token 严格单调递增，不与已签发的当代令牌发生代际碰撞。
		generation = g.store.nextRefreshGeneration(claims.GrantID, claims.Generation)
	}
	refresh, err := g.store.signRefreshToken(refreshTokenClaims{
		GrantID:    data.TokenInfo.GetUserID(),
		Generation: generation,
	})
	if err != nil {
		return "", "", err
	}
	return access, refresh, nil
}

var _ gooauth2.ClientStore = oauthClientStore{}
var _ gooauth2.AuthorizeGenerate = oauthAuthorizeGenerator{}
var _ gooauth2.AccessGenerate = oauthAccessGenerator{}
