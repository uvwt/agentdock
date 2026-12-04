package httpx

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/uvwt/agentdock/internal/auth"
)

func TestOAuthRefreshUpgradesLegacyGrantWithoutScope(t *testing.T) {
	t.Setenv("AGENTDOCK_OAUTH_PASSWORD", "")
	t.Setenv("AGENTDOCK_OAUTH_TOKEN_SECRET", "test-refresh-signing-key-32-bytes-long")
	cfg := oauthTestConfig(t)
	path := filepath.Join(t.TempDir(), "state-v1.json")
	openStore := func() *auth.OAuthStore {
		store, err := auth.NewPersistentOAuthStore(path, oauthSigningKey())
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	readState := func() map[string]json.RawMessage {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var state map[string]json.RawMessage
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	readGrants := func(state map[string]json.RawMessage) map[string]map[string]json.RawMessage {
		var grants map[string]map[string]json.RawMessage
		if err := json.Unmarshal(state["grants"], &grants); err != nil {
			t.Fatal(err)
		}
		if len(grants) != 1 {
			t.Fatalf("persisted grant count = %d, want 1", len(grants))
		}
		return grants
	}

	issued := issueOAuthTokenForTTLTest(t, cfg, openStore())
	var initial struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.RefreshToken == "" {
		t.Fatal("initial authorization did not issue a refresh token")
	}

	// Simulate the old on-disk format while preserving the original grant and token binding.
	state := readState()
	grants := readGrants(state)
	var grantID, clientID string
	for id, grant := range grants {
		grantID = id
		if err := json.Unmarshal(grant["client_id"], &clientID); err != nil {
			t.Fatal(err)
		}
		delete(grant, "scope")
	}
	legacyGrants, err := json.Marshal(grants)
	if err != nil {
		t.Fatal(err)
	}
	state["grants"] = legacyGrants
	legacyState, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacyState, 0o600); err != nil {
		t.Fatal(err)
	}

	// Reopen from disk and refresh without an authorization request or a scope parameter.
	store := openStore()
	response := postTokenRequest(t, cfg, store, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {initial.RefreshToken},
		"client_id":     {clientID},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("legacy refresh status = %d; body=%s", response.Code, response.Body.String())
	}
	var refreshed struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed.Scope != "mcp" {
		t.Fatalf("refreshed scope = %q, want mcp", refreshed.Scope)
	}
	assertAccessTokenScope(t, cfg, store, refreshed.AccessToken, "mcp")

	var persistedScope string
	if err := json.Unmarshal(readGrants(readState())[grantID]["scope"], &persistedScope); err != nil {
		t.Fatalf("read scope written back to original grant: %v", err)
	}
	if persistedScope != "mcp" {
		t.Fatalf("persisted scope = %q, want mcp", persistedScope)
	}
}
