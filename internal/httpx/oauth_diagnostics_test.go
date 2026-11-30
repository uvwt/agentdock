package httpx

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/uvwt/agentdock/internal/auth"
	"github.com/uvwt/agentdock/internal/config"
)

func TestOAuthTokenDiagnosticsLogSanitizedErrorsAndNeverLeakSecrets(t *testing.T) {
	t.Setenv("AGENTDOCK_OAUTH_PASSWORD", "")
	t.Setenv("AGENTDOCK_OAUTH_TOKEN_SECRET", "token-signing-secret")

	var logs bytes.Buffer
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	cfg := oauthTestConfig(t)
	store := auth.NewOAuthStore()
	clientID := oauthRegisteredClientID(t, store, oauthTestRedirect)
	resource := cfg.OAuthServerURL + "/mcp"

	// 1. 首次授权换取令牌 -> 200
	firstResponse := issueOAuthTokenForTTLTest(t, cfg, store)
	var firstPayload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(firstResponse.Body.Bytes(), &firstPayload); err != nil {
		t.Fatal(err)
	}

	// 找到该次授权注册的 client_id 以便刷新测试
	registeredClientID := clientID
	// 直接为指定 clientID 发一组 token，方便精确验证 client_id 与 refresh_token 均不泄露
	authorizeValues := url.Values{
		"response_type":         {"code"},
		"client_id":             {registeredClientID},
		"redirect_uri":          {oauthTestRedirect},
		"code_challenge":        {oauthTestChallenge},
		"code_challenge_method": {"S256"},
		"resource":              {resource},
		"state":                 {"diag-state"},
	}
	authResp := issueOAuthTokenForClient(t, cfg, store, registeredClientID, authorizeValues)
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(authResp.Body.Bytes(), &tokens); err != nil {
		t.Fatal(err)
	}

	// 2. 正常刷新 -> 200
	refreshOK := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokens.RefreshToken},
		"client_id":     {registeredClientID},
	})
	if refreshOK.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body = %s", refreshOK.Code, refreshOK.Body.String())
	}
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(refreshOK.Body.Bytes(), &refreshed); err != nil {
		t.Fatal(err)
	}

	// 3. 30s 宽限期内首次提交 N-1 refresh_token -> 200 安全收敛（refresh_grace_accepted），同时上一代 access 仍可访问 /mcp
	graceResp := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokens.RefreshToken},
		"client_id":     {registeredClientID},
		"resource":      {resource},
	})
	if graceResp.Code != http.StatusOK {
		t.Fatalf("grace refresh status = %d, body = %s", graceResp.Code, graceResp.Body.String())
	}
	var graceRefreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(graceResp.Body.Bytes(), &graceRefreshed); err != nil {
		t.Fatal(err)
	}
	assertAuthorizedAccessToken(t, cfg, store, refreshed.AccessToken)
	assertAuthorizedAccessToken(t, cfg, store, graceRefreshed.AccessToken)

	// 4. 同周期再次重放旧 refresh_token（此时已是 N-2 且超出宽限次数）-> 400 invalid_grant 并吊销整条 Grant
	replayResp := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokens.RefreshToken},
		"client_id":     {registeredClientID},
		"resource":      {resource},
	})
	assertOAuthError(t, replayResp, http.StatusBadRequest, "invalid_grant")
	revokedCurrentReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	revokedCurrentReq.Header.Set("Authorization", "Bearer "+graceRefreshed.AccessToken)
	if authorizedOAuth(revokedCurrentReq, cfg, store) {
		t.Fatal("current access token remained valid after refresh replay revocation")
	}
	revokedGraceReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	revokedGraceReq.Header.Set("Authorization", "Bearer "+refreshed.AccessToken)
	if authorizedOAuth(revokedGraceReq, cfg, store) {
		t.Fatal("previous grace access token remained valid after refresh replay revocation")
	}

	// 4. 不支持的 grant_type -> 400 unsupported_grant_type
	secretGrantType := "secret_custom_grant_value"
	badGrantResp := postTokenRequest(t, cfg, store, url.Values{
		"grant_type": {secretGrantType},
		"client_id":  {registeredClientID},
	})
	assertOAuthError(t, badGrantResp, http.StatusBadRequest, "unsupported_grant_type")

	// 5. 空 resource -> 400 invalid_target
	emptyTargetResp := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshed.RefreshToken},
		"client_id":     {registeredClientID},
		"resource":      {""},
	})
	assertOAuthError(t, emptyTargetResp, http.StatusBadRequest, "invalid_target")

	// 6. 携带 client_secret -> 400 invalid_client
	secretValue := "super-secret-client-credential"
	badClientResp := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshed.RefreshToken},
		"client_id":     {registeredClientID},
		"client_secret": {secretValue},
	})
	assertOAuthError(t, badClientResp, http.StatusBadRequest, "invalid_client")

	rawLogs := logs.String()
	sensitiveValues := []string{
		firstPayload.AccessToken,
		firstPayload.RefreshToken,
		tokens.AccessToken,
		tokens.RefreshToken,
		refreshed.AccessToken,
		refreshed.RefreshToken,
		graceRefreshed.AccessToken,
		graceRefreshed.RefreshToken,
		registeredClientID,
		secretValue,
		secretGrantType,
		oauthTestVerifier,
		"token-signing-secret",
	}
	for _, secret := range sensitiveValues {
		if secret != "" && strings.Contains(rawLogs, secret) {
			t.Fatalf("OAuth token diagnostic logs leaked sensitive value %q:\n%s", secret, rawLogs)
		}
	}

	records := parseHTTPXLogRecords(t, rawLogs)
	if !hasHTTPXLogMatch(records, "OAuth token issued", "grant_type", "refresh_token") {
		t.Fatalf("missing OAuth token issued log for refresh_token:\n%s", rawLogs)
	}
	if !hasHTTPXLogMatch(records, "OAuth refresh token accepted in grace window", "reason", "refresh_grace_accepted") {
		t.Fatalf("missing refresh_grace_accepted log:\n%s", rawLogs)
	}
	if !hasHTTPXLogMatch(records, "OAuth refresh token rejected", "reason", "refresh_replay_revoked") {
		t.Fatalf("missing refresh_replay_revoked log:\n%s", rawLogs)
	}
	if !hasHTTPXLogMatch(records, "OAuth token response error", "oauth_error", "invalid_grant") {
		t.Fatalf("missing OAuth token response error log for invalid_grant:\n%s", rawLogs)
	}
	if !hasHTTPXLogMatch(records, "OAuth token request rejected", "oauth_error", "unsupported_grant_type") {
		t.Fatalf("missing OAuth token request rejected log for unsupported_grant_type:\n%s", rawLogs)
	}
	if !hasHTTPXLogMatch(records, "OAuth token request rejected", "oauth_error", "invalid_target") {
		t.Fatalf("missing OAuth token request rejected log for invalid_target:\n%s", rawLogs)
	}
	if !hasHTTPXLogMatch(records, "OAuth token client rejected", "oauth_error", "invalid_client") {
		t.Fatalf("missing OAuth token client rejected log for invalid_client:\n%s", rawLogs)
	}
}

func issueOAuthTokenForClient(
	t *testing.T,
	cfg config.Config,
	store *auth.OAuthStore,
	clientID string,
	authorizeValues url.Values,
) *httptest.ResponseRecorder {
	t.Helper()
	authorizeResponse := httptest.NewRecorder()
	handleAuthorizeForTest(
		authorizeResponse,
		httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authorizeValues.Encode(), nil),
		cfg,
		store,
	)
	if authorizeResponse.Code != http.StatusFound {
		t.Fatalf("authorize status = %d; body=%s", authorizeResponse.Code, authorizeResponse.Body.String())
	}
	location, err := url.Parse(authorizeResponse.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	if code == "" {
		t.Fatalf("authorization redirect = %s", location)
	}
	response := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {oauthTestRedirect},
		"client_id":     {clientID},
		"code_verifier": {oauthTestVerifier},
		"resource":      {authorizeValues.Get("resource")},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("token status = %d; body=%s", response.Code, response.Body.String())
	}
	return response
}

func parseHTTPXLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func hasHTTPXLogMatch(records []map[string]any, msg, field, value string) bool {
	for _, record := range records {
		if record["msg"] == msg && record[field] == value {
			return true
		}
	}
	return false
}

func TestOAuthTokenHTTPConcurrentRefreshAndInFlightMCPAccess(t *testing.T) {
	t.Setenv("AGENTDOCK_OAUTH_PASSWORD", "")
	t.Setenv("AGENTDOCK_OAUTH_TOKEN_SECRET", "token-signing-secret")

	cfg := oauthTestConfig(t)
	store := auth.NewOAuthStore()
	clientID := oauthRegisteredClientID(t, store, oauthTestRedirect)
	resource := cfg.OAuthServerURL + "/mcp"

	authResp := issueOAuthTokenForClient(t, cfg, store, clientID, url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {oauthTestRedirect},
		"code_challenge":        {oauthTestChallenge},
		"code_challenge_method": {"S256"},
		"resource":              {resource},
		"state":                 {"race-state"},
	})
	var initial struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(authResp.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}

	// 两个并发 /oauth/token refresh 请求携带同一代 gen1 refresh_token 应全部 200 收敛且不吊销 Grant。
	type tokenPair struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	responses := make([]*httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			responses[idx] = postTokenRequest(t, cfg, store, url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {initial.RefreshToken},
				"client_id":     {clientID},
				"resource":      {resource},
			})
		}(i)
	}
	close(start)
	wg.Wait()

	pairs := make([]tokenPair, 2)
	for i, resp := range responses {
		if resp.Code != http.StatusOK {
			t.Fatalf("concurrent HTTP refresh[%d] status = %d, body = %s", i, resp.Code, resp.Body.String())
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &pairs[i]); err != nil {
			t.Fatal(err)
		}
		if pairs[i].AccessToken == "" || pairs[i].RefreshToken == "" {
			t.Fatalf("concurrent HTTP refresh[%d] returned empty token: %#v", i, pairs[i])
		}
	}

	// 两份并发刷新产出的 access_token（当代 + 上一代宽限）在 /mcp 鉴权中均应放行。
	assertAuthorizedAccessToken(t, cfg, store, pairs[0].AccessToken)
	assertAuthorizedAccessToken(t, cfg, store, pairs[1].AccessToken)
}
