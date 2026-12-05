package httpx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uvwt/agentdock/internal/app"
	"github.com/uvwt/agentdock/internal/auth"
	"github.com/uvwt/agentdock/internal/config"
	"github.com/uvwt/agentdock/internal/mcp"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{AgentDockDefaultDir: root, AgentDockHome: filepath.Join(root, ".agentdock")}
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	return cfg
}

func newLocalRuntimeRequest(method, target string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, target, body)
	request.Host = "127.0.0.1:8765"
	request.RemoteAddr = "127.0.0.1:54321"
	return request
}

func newMCPRequest(method, target string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, target, body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	return request
}

func TestHTTPServerHasDefensiveConnectionLimits(t *testing.T) {
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	server := newHTTPServer("127.0.0.1:0", handler)
	if server.Addr != "127.0.0.1:0" || server.Handler == nil {
		t.Fatalf("server = %#v", server)
	}
	if server.ReadHeaderTimeout != 10*time.Second || server.ReadTimeout != 15*time.Second || server.IdleTimeout != 60*time.Second {
		t.Fatalf("timeouts = header:%s read:%s idle:%s", server.ReadHeaderTimeout, server.ReadTimeout, server.IdleTimeout)
	}
	if server.MaxHeaderBytes != 1<<20 {
		t.Fatalf("MaxHeaderBytes = %d, want %d", server.MaxHeaderBytes, 1<<20)
	}
}

func TestMCPEndpointNotificationReturnsAcceptedWithEmptyBody(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := mcpEndpointHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())

	req := newMCPRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusAccepted)
	}
	if body := recorder.Body.String(); body != "" {
		t.Fatalf("body = %q, want empty", body)
	}
}

func TestMCPEndpointRejectsTrailingJSONValue(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := mcpEndpointHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"} {"jsonrpc":"2.0","id":2,"method":"ping"}`
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newMCPRequest(http.MethodPost, "/mcp", strings.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !strings.Contains(recorder.Body.String(), `"code":-32700`) || !strings.Contains(recorder.Body.String(), "exactly one JSON value") {
		t.Fatalf("response = %s", recorder.Body.String())
	}
}

func TestMCPEndpointRejectsOversizedBody(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := mcpEndpointHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + strings.Repeat(" ", (1<<20)+1)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newMCPRequest(http.MethodPost, "/mcp", strings.NewReader(body)))
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d; response=%s", recorder.Code, http.StatusRequestEntityTooLarge, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "request body exceeds 1048576 bytes") {
		t.Fatalf("response = %s", recorder.Body.String())
	}
}

func TestRuntimeAPIRequiresBearerWhenConfigured(t *testing.T) {
	cfg := testConfig(t)
	cfg.AuthToken = "secret-token"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())

	req := newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/status", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestRuntimeAPIStatusWithBearer(t *testing.T) {
	cfg := testConfig(t)
	cfg.AuthToken = "secret-token"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())

	req := newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/status", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"source":"agentdock-api"`) {
		t.Fatalf("body missing source: %s", body)
	}
	if strings.Contains(body, "secret-token") {
		t.Fatalf("status response leaked token: %s", body)
	}
}

func TestRuntimeAPIAnalyticsNoAuthRequiresDirectLoopback(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())

	proxied := newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/analytics", nil)
	proxied.RemoteAddr = "127.0.0.1:54321"
	proxied.Host = "public.example"
	proxied.Header.Set("CF-Ray", "abc")
	proxyRecorder := httptest.NewRecorder()
	handler.ServeHTTP(proxyRecorder, proxied)
	if proxyRecorder.Code != http.StatusForbidden {
		t.Fatalf("proxied status = %d, want %d", proxyRecorder.Code, http.StatusForbidden)
	}

	local := newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/analytics", nil)
	local.RemoteAddr = "127.0.0.1:54321"
	local.Host = "127.0.0.1:27123"
	localRecorder := httptest.NewRecorder()
	handler.ServeHTTP(localRecorder, local)
	if localRecorder.Code != http.StatusOK {
		t.Fatalf("local status = %d, want %d; body=%s", localRecorder.Code, http.StatusOK, localRecorder.Body.String())
	}
	if !strings.Contains(localRecorder.Body.String(), `"recent_capacity":500`) {
		t.Fatalf("analytics response missing capacity: %s", localRecorder.Body.String())
	}
}

func TestRuntimeAPIAnalyticsAllowsAuthenticatedRemote(t *testing.T) {
	cfg := testConfig(t)
	cfg.AuthToken = "secret-token"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())

	req := newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/analytics", nil)
	req.RemoteAddr = "198.51.100.10:443"
	req.Host = "agentdock.example"
	req.Header.Set("Authorization", "Bearer secret-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
}

func TestRuntimeAPISkillsNoAuthWhenUnconfigured(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())

	req := newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/skills", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"skills"`) {
		t.Fatalf("body missing skills: %s", recorder.Body.String())
	}
}

func TestRuntimeAPIRejectsInvalidTaskQuery(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())
	tests := []struct {
		name string
		url  string
		code string
	}{
		{name: "non-integer limit", url: "/internal/runtime/tasks?limit=many", code: "INVALID_LIMIT"},
		{name: "negative limit", url: "/internal/runtime/tasks?limit=-1", code: "INVALID_LIMIT"},
		{name: "excessive limit", url: "/internal/runtime/tasks?limit=201", code: "INVALID_LIMIT"},
		{name: "invalid status", url: "/internal/runtime/tasks?status=paused", code: "INVALID_STATUS"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, newLocalRuntimeRequest(http.MethodGet, test.url, nil))
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("body missing code %s: %s", test.code, recorder.Body.String())
			}
		})
	}
}

func TestRuntimeAPIDeletesOnlySelectedTask(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	createTask := func(title string) string {
		t.Helper()
		created, err := runtime.Call(context.Background(), "task_manage", map[string]any{
			"action":                "create",
			"title":                 title,
			"goal":                  "Verify Runtime API task deletion",
			"steps":                 []map[string]any{{"id": "verify", "title": "Verify deletion"}},
			"completion_conditions": []string{"only the selected task is deleted"},
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		taskID, _ := created["task_id"].(string)
		if taskID == "" {
			t.Fatalf("created task missing id: %#v", created)
		}
		return taskID
	}
	deletedTaskID := createTask("Delete me")
	keptTaskID := createTask("Keep me")

	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newLocalRuntimeRequest(http.MethodDelete, "/internal/runtime/tasks/"+deletedTaskID, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	var payload struct {
		Action      string `json:"action"`
		TaskID      string `json:"task_id"`
		DeletedTask struct {
			Title string `json:"title"`
		} `json:"deleted_task"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Action != "delete" || payload.TaskID != deletedTaskID || payload.DeletedTask.Title != "Delete me" {
		t.Fatalf("unexpected delete response: %#v", payload)
	}

	deletedRecorder := httptest.NewRecorder()
	handler.ServeHTTP(deletedRecorder, newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/tasks/"+deletedTaskID, nil))
	if deletedRecorder.Code != http.StatusNotFound || !strings.Contains(deletedRecorder.Body.String(), `"code":"TASK_NOT_FOUND"`) {
		t.Fatalf("deleted task lookup status=%d body=%s", deletedRecorder.Code, deletedRecorder.Body.String())
	}
	keptRecorder := httptest.NewRecorder()
	handler.ServeHTTP(keptRecorder, newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/tasks/"+keptTaskID, nil))
	if keptRecorder.Code != http.StatusOK {
		t.Fatalf("kept task lookup status=%d body=%s", keptRecorder.Code, keptRecorder.Body.String())
	}
}

func TestRuntimeAPIUnknownRouteReturnsNotFound(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newLocalRuntimeRequest(http.MethodGet, "/internal/runtime/unknown", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusNotFound, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"code":"NOT_FOUND"`) {
		t.Fatalf("body missing NOT_FOUND code: %s", recorder.Body.String())
	}
}

func TestRuntimeAPIMethodContract(t *testing.T) {
	cfg := testConfig(t)
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := runtimeAPIHandler(runtime, cfg, auth.NewOAuthStore())
	tests := []struct {
		method string
		path   string
		status int
		allow  string
	}{
		{method: http.MethodGet, path: "/internal/runtime/status", status: http.StatusOK},
		{method: http.MethodGet, path: "/internal/runtime/overview", status: http.StatusOK},
		{method: http.MethodGet, path: "/internal/runtime/diagnostics", status: http.StatusOK},
		{method: http.MethodPost, path: "/internal/runtime/capabilities", status: http.StatusOK},
		{method: http.MethodGet, path: "/internal/runtime/resource-library", status: http.StatusOK},
		{method: http.MethodDelete, path: "/internal/runtime/resource-library", status: http.StatusMethodNotAllowed, allow: "GET, POST"},
		{method: http.MethodPost, path: "/internal/runtime/status", status: http.StatusMethodNotAllowed, allow: "GET"},
		{method: http.MethodPost, path: "/internal/runtime/tasks/tsk_1234567890abcdef", status: http.StatusMethodNotAllowed, allow: "GET, DELETE"},
		{method: http.MethodDelete, path: "/internal/runtime/tasks", status: http.StatusMethodNotAllowed, allow: "GET"},
		{method: http.MethodDelete, path: "/internal/runtime/capabilities", status: http.StatusMethodNotAllowed, allow: "GET, POST"},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, newLocalRuntimeRequest(test.method, test.path, nil))
			if recorder.Code != test.status {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, test.status, recorder.Body.String())
			}
			if got := recorder.Header().Get("Allow"); got != test.allow {
				t.Fatalf("Allow = %q, want %q", got, test.allow)
			}
		})
	}
}

func TestAgentDockContextRequiresBearerEvenOnLoopback(t *testing.T) {
	cfg := testConfig(t)
	cfg.Host = "127.0.0.1"
	cfg.AuthToken = "secret-token"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	handler := agentDockContextHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())

	req := newLocalRuntimeRequest(http.MethodGet, "/context", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if !strings.HasPrefix(recorder.Header().Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("WWW-Authenticate = %q, want Bearer challenge", recorder.Header().Get("WWW-Authenticate"))
	}
}

func TestAgentDockContextAcceptsBearer(t *testing.T) {
	cfg := testConfig(t)
	cfg.AuthToken = "secret-token"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	handler := agentDockContextHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())

	req := newLocalRuntimeRequest(http.MethodGet, "/context", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
}

func TestServerURLAloneDoesNotRequireAuthOrDeclareOAuth(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthServerURL = "https://agentdock.example.com"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	handler := mcpEndpointHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())

	req := newMCPRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusAccepted, recorder.Body.String())
	}

	card := serverCard(cfg, httptest.NewRequest(http.MethodGet, "/.well-known/mcp.json", nil))
	authInfo := card["auth"].(map[string]any)
	if authInfo["type"] != "none" {
		t.Fatalf("auth type = %v, want none", authInfo["type"])
	}
}

func TestServerCardDeclaresOAuthOnlyWhenOAuthEnabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthEnabled = true
	cfg.OAuthServerURL = "https://agentdock.example.com"
	card := serverCard(cfg, httptest.NewRequest(http.MethodGet, "/.well-known/mcp.json", nil))
	authInfo := card["auth"].(map[string]any)
	if authInfo["type"] != "oauth2" {
		t.Fatalf("auth type = %v, want oauth2", authInfo["type"])
	}
	if authInfo["authorizationUrl"] != "https://agentdock.example.com/oauth/authorize" {
		t.Fatalf("authorizationUrl = %v", authInfo["authorizationUrl"])
	}
	metadata := oauthMetadata(cfg, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if metadata["issuer"] != "https://agentdock.example.com" {
		t.Fatalf("issuer = %v", metadata["issuer"])
	}
	if metadata["token_endpoint"] != "https://agentdock.example.com/oauth/token" {
		t.Fatalf("token_endpoint = %v", metadata["token_endpoint"])
	}
	if metadata["registration_endpoint"] != "https://agentdock.example.com/register" {
		t.Fatalf("registration_endpoint = %v", metadata["registration_endpoint"])
	}
}

func TestOAuthMetadataUsesPublicPKCEClients(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthEnabled = true
	cfg.OAuthServerURL = "https://agentdock.example.com"

	metadata := oauthMetadata(cfg, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	methods, ok := metadata["token_endpoint_auth_methods_supported"].([]string)
	if !ok || len(methods) != 1 || methods[0] != "none" {
		t.Fatalf("auth methods = %#v, want none", metadata["token_endpoint_auth_methods_supported"])
	}
	if supported, ok := metadata["resource_indicators_supported"].(bool); !ok || !supported {
		t.Fatalf("resource_indicators_supported = %#v", metadata["resource_indicators_supported"])
	}
	grantTypes, ok := metadata["grant_types_supported"].([]string)
	if !ok || !containsString(grantTypes, "authorization_code") || !containsString(grantTypes, "refresh_token") {
		t.Fatalf("grant_types_supported = %#v", metadata["grant_types_supported"])
	}
}

func TestClientAuthenticationFailureReasonRequiresRegisteredPublicClient(t *testing.T) {
	t.Setenv("AGENTDOCK_OAUTH_TOKEN_SECRET", "token-secret")
	redirectURI := "https://client.example/callback"
	store := auth.NewOAuthStore()
	clientID, err := store.RegisterClient(
		"test client",
		[]string{redirectURI},
		[]string{"authorization_code", "refresh_token"},
	)
	if err != nil {
		t.Fatal(err)
	}

	request := func(values url.Values) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	}
	validValues := url.Values{"client_id": {clientID}, "redirect_uri": {redirectURI}}
	if reason := clientAuthenticationFailureReason(request(validValues), "authorization_code", store); reason != "" {
		t.Fatalf("registered public client rejected: %s", reason)
	}

	withAuthorization := request(validValues)
	withAuthorization.Header.Set("Authorization", "Bearer redacted")
	if reason := clientAuthenticationFailureReason(withAuthorization, "authorization_code", store); reason != "authorization_header_present" {
		t.Fatalf("authorization header reason = %q", reason)
	}

	withEmptySecretValues := url.Values{"client_id": {clientID}, "redirect_uri": {redirectURI}, "client_secret": {""}}
	if reason := clientAuthenticationFailureReason(request(withEmptySecretValues), "authorization_code", store); reason != "client_secret_present" {
		t.Fatalf("empty client_secret field reason = %q", reason)
	}

	unknownClientValues := url.Values{"client_id": {"unknown-client"}, "redirect_uri": {redirectURI}}
	if reason := clientAuthenticationFailureReason(request(unknownClientValues), "authorization_code", store); reason != "client_id_unregistered" {
		t.Fatalf("unknown client reason = %q", reason)
	}

	wrongRedirectValues := url.Values{"client_id": {clientID}, "redirect_uri": {"https://other.example/callback"}}
	if reason := clientAuthenticationFailureReason(request(wrongRedirectValues), "authorization_code", store); reason != "redirect_uri_mismatch" {
		t.Fatalf("redirect mismatch reason = %q", reason)
	}
}

func TestBearerChallengeReferencesPathSpecificResourceMetadata(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthEnabled = true
	cfg.OAuthServerURL = "https://agentdock.example.com"
	recorder := httptest.NewRecorder()
	request := newMCPRequest(http.MethodPost, "/mcp", nil)
	setBearerChallenge(recorder, cfg, request, false)
	want := `Bearer realm="OAuth", resource_metadata="https://agentdock.example.com/.well-known/oauth-protected-resource/mcp", scope="mcp"`
	if got := recorder.Header().Get("WWW-Authenticate"); got != want {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, want)
	}
	recorder = httptest.NewRecorder()
	setBearerChallenge(recorder, cfg, request, true)
	want = `Bearer realm="OAuth", resource_metadata="https://agentdock.example.com/.well-known/oauth-protected-resource/mcp", scope="mcp", error="invalid_token"`
	if got := recorder.Header().Get("WWW-Authenticate"); got != want {
		t.Fatalf("invalid-token WWW-Authenticate = %q, want %q", got, want)
	}
}

func TestMCPOAuthUnauthorizedKeepsExplicitBody(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthEnabled = true
	cfg.OAuthServerURL = "https://agentdock.example.com"
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	handler := mcpEndpointHandler(mcp.NewServer(runtime, cfg), cfg, auth.NewOAuthStore())

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newMCPRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if strings.TrimSpace(recorder.Body.String()) == "" || !strings.Contains(recorder.Body.String(), "unauthorized") {
		t.Fatalf("body = %q, want explicit unauthorized text", recorder.Body.String())
	}
	want := `Bearer realm="OAuth", resource_metadata="https://agentdock.example.com/.well-known/oauth-protected-resource/mcp", scope="mcp"`
	if got := recorder.Header().Get("WWW-Authenticate"); got != want {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, want)
	}
}

func TestFixedWindowLimiterResetsAfterWindow(t *testing.T) {
	limiter := newFixedWindowLimiter(2, time.Minute)
	now := time.Now()
	if !limiter.Allow("client", now) || !limiter.Allow("client", now) {
		t.Fatal("limiter rejected requests within allowance")
	}
	if limiter.Allow("client", now) {
		t.Fatal("limiter accepted request above allowance")
	}
	if !limiter.Allow("client", now.Add(time.Minute)) {
		t.Fatal("limiter did not reset after its window")
	}
}

func TestRegisterOAuthRoutesExposesOnlyCanonicalEndpoints(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthEnabled = true
	cfg.OAuthServerURL = "https://agentdock.example.com"
	mux := http.NewServeMux()
	registerOAuthRoutes(mux, cfg, auth.NewOAuthStore())

	canonical := []struct {
		path       string
		wantStatus int
	}{
		{path: "/.well-known/oauth-authorization-server", wantStatus: http.StatusOK},
		{path: "/.well-known/oauth-protected-resource/mcp", wantStatus: http.StatusOK},
		{path: "/register", wantStatus: http.StatusMethodNotAllowed},
		{path: "/oauth/authorize", wantStatus: http.StatusBadRequest},
		{path: "/oauth/token", wantStatus: http.StatusMethodNotAllowed},
	}
	for _, endpoint := range canonical {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, endpoint.path, nil))
		if recorder.Code != endpoint.wantStatus {
			t.Fatalf("canonical endpoint %s status = %d, want %d", endpoint.path, recorder.Code, endpoint.wantStatus)
		}
	}

	for _, oldPath := range []string{
		"/authorize",
		"/token",
		"/.well-known/openid-configuration",
		"/.well-known/oauth-protected-resource",
		"/mcp/.well-known/oauth-protected-resource",
	} {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, oldPath, nil))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("old OAuth endpoint %s status = %d, want %d", oldPath, recorder.Code, http.StatusNotFound)
		}
	}
}

func TestOAuthMetadataEndpointsAllowGetAndHead(t *testing.T) {
	cfg := oauthTestConfig(t)
	mux := http.NewServeMux()
	registerOAuthRoutes(mux, cfg, auth.NewOAuthStore())
	for _, path := range []string{
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-protected-resource/mcp",
	} {
		getResponse := httptest.NewRecorder()
		mux.ServeHTTP(getResponse, httptest.NewRequest(http.MethodGet, path, nil))
		if getResponse.Code != http.StatusOK || getResponse.Header().Get("Content-Type") != "application/json" || getResponse.Body.Len() == 0 {
			t.Fatalf("GET %s status=%d Content-Type=%q bodyLen=%d", path, getResponse.Code, getResponse.Header().Get("Content-Type"), getResponse.Body.Len())
		}

		headResponse := httptest.NewRecorder()
		mux.ServeHTTP(headResponse, httptest.NewRequest(http.MethodHead, path, nil))
		if headResponse.Code != http.StatusOK || headResponse.Header().Get("Content-Type") != "application/json" || headResponse.Body.Len() != 0 {
			t.Fatalf("HEAD %s status=%d Content-Type=%q bodyLen=%d", path, headResponse.Code, headResponse.Header().Get("Content-Type"), headResponse.Body.Len())
		}

		postResponse := httptest.NewRecorder()
		mux.ServeHTTP(postResponse, httptest.NewRequest(http.MethodPost, path, nil))
		if postResponse.Code != http.StatusMethodNotAllowed || postResponse.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST %s status=%d Allow=%q", path, postResponse.Code, postResponse.Header().Get("Allow"))
		}
	}
}

func TestRegisterOAuthRoutesDoesNothingWhenOAuthDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthServerURL = "https://agentdock.example.com"
	mux := http.NewServeMux()
	registerOAuthRoutes(mux, cfg, auth.NewOAuthStore())

	for _, path := range []string{
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-protected-resource/mcp",
		"/register",
		"/oauth/authorize",
		"/oauth/token",
	} {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("disabled OAuth endpoint %s status = %d, want %d", path, recorder.Code, http.StatusNotFound)
		}
	}
}

func TestAuthorizedOAuthFalseWhenOAuthDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.OAuthServerURL = "https://agentdock.example.com"
	t.Setenv("AGENTDOCK_OAUTH_TOKEN_SECRET", "token-secret")
	req := newMCPRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer disabled-oauth-token")
	if authorizedOAuth(req, cfg, auth.NewOAuthStore()) {
		t.Fatalf("authorizedOAuth() = true when OAuth is disabled")
	}
}

func TestServeHTTPStopsCleanlyWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	server := newHTTPServer("127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, server) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveHTTP did not stop after context cancellation")
	}
}

func TestRequestRemoteIPOnlyTrustsConfiguredProxyChain(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		forwarded  string
		trusted    []string
		want       string
	}{
		{name: "untrusted direct peer ignores spoofed header", remoteAddr: "198.51.100.10:443", forwarded: "203.0.113.99", trusted: []string{"127.0.0.0/8"}, want: "198.51.100.10"},
		{name: "trusted proxy uses nearest untrusted hop", remoteAddr: "127.0.0.1:1234", forwarded: "203.0.113.9, 10.1.2.3", trusted: []string{"127.0.0.0/8", "10.0.0.0/8"}, want: "203.0.113.9"},
		{name: "attacker prefix cannot replace nearest client", remoteAddr: "127.0.0.1:1234", forwarded: "192.0.2.123, 198.51.100.25", trusted: []string{"127.0.0.0/8"}, want: "198.51.100.25"},
		{name: "invalid chain falls back to direct proxy", remoteAddr: "127.0.0.1:1234", forwarded: "bad-value", trusted: []string{"127.0.0.0/8"}, want: "127.0.0.1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://agent.test/oauth/authorize", nil)
			req.RemoteAddr = test.remoteAddr
			req.Header.Set("X-Forwarded-For", test.forwarded)
			if got := requestRemoteIP(req, config.Config{TrustedProxyCIDRs: test.trusted}); got != test.want {
				t.Fatalf("requestRemoteIP() = %q, want %q", got, test.want)
			}
		})
	}
}
