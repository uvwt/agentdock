//go:build windows

package desktopruntime

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	agentconfig "github.com/uvwt/agentdock/internal/config"
)

func TestEffectiveOAuthAccessTokenTTL(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		inherited  string
		want       string
	}{
		{name: "persisted wins", configured: "30d", inherited: "1h", want: "30d"},
		{name: "env fallback", inherited: "24h", want: "24h"},
		{name: "core default", want: ""},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := effectiveOAuthAccessTokenTTL(test.configured, test.inherited); got != test.want {
				t.Fatalf("effectiveOAuthAccessTokenTTL(%q, %q) = %q, want %q", test.configured, test.inherited, got, test.want)
			}
		})
	}
}

func TestLoadControlPanelSettingsValidatesOAuthAccessTokenTTL(t *testing.T) {
	root := t.TempDir()
	settingsPath := filepath.Join(root, "control-panel-settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"port":8765,"log_level":"info","oauth_access_token_ttl":"never"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := loadControlPanelSettings(root, 8765)
	if err != nil {
		t.Fatalf("loadControlPanelSettings() error = %v", err)
	}
	if settings.OAuthAccessTokenTTL != "never" {
		t.Fatalf("OAuthAccessTokenTTL = %q, want never", settings.OAuthAccessTokenTTL)
	}
	if settings.MCPAppsMode != agentconfig.MCPAppsModeFull {
		t.Fatalf("legacy settings without MCP Apps fields mode = %q, want full", settings.MCPAppsMode)
	}

	if err := os.WriteFile(settingsPath, []byte(`{"port":8765,"log_level":"info","mcp_apps_enabled":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err = loadControlPanelSettings(root, 8765)
	if err != nil {
		t.Fatalf("loadControlPanelSettings() legacy MCP Apps error = %v", err)
	}
	if settings.MCPAppsMode != agentconfig.MCPAppsModeOff {
		t.Fatalf("legacy mcp_apps_enabled=false mode = %q, want off", settings.MCPAppsMode)
	}

	if err := os.WriteFile(settingsPath, []byte(`{"port":8765,"log_level":"info","mcp_apps_enabled":false,"mcp_apps_mode":"compact"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err = loadControlPanelSettings(root, 8765)
	if err != nil {
		t.Fatalf("loadControlPanelSettings() explicit MCP Apps mode error = %v", err)
	}
	if settings.MCPAppsMode != agentconfig.MCPAppsModeCompact {
		t.Fatalf("explicit mcp_apps_mode mode = %q, want compact", settings.MCPAppsMode)
	}

	if err := os.WriteFile(settingsPath, []byte(`{"port":8765,"log_level":"info","oauth_access_token_ttl":"59s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadControlPanelSettings(root, 8765); err == nil {
		t.Fatal("loadControlPanelSettings() accepted invalid OAuth access token TTL")
	}
}

func TestLoadControlPanelSettingsMigratesLegacyACPToProfile(t *testing.T) {
	root := t.TempDir()
	settingsPath := filepath.Join(root, "control-panel-settings.json")
	command := filepath.Join(root, "custom-acp.exe")
	legacy, err := json.Marshal(map[string]any{
		"port": 8765, "log_level": "info", "acp_enabled": true,
		"acp_agent": "custom", "acp_command": command, "acp_args": []string{"--stdio"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	settings, err := loadControlPanelSettings(root, 8765)
	if err != nil {
		t.Fatalf("loadControlPanelSettings() error = %v", err)
	}
	if settings.ACPDefaultProfile != "custom" || len(settings.ACPProfiles) != 1 {
		t.Fatalf("legacy ACP migration = default %q profiles %#v", settings.ACPDefaultProfile, settings.ACPProfiles)
	}
	profile := settings.ACPProfiles[0]
	if profile.ID != "custom" || profile.Kind != "custom" || profile.Command != filepath.Clean(command) || !profile.Enabled {
		t.Fatalf("legacy ACP profile = %#v", profile)
	}
	if len(profile.Args) != 1 || profile.Args[0] != "--stdio" {
		t.Fatalf("legacy ACP args = %#v", profile.Args)
	}
}

func TestLoadControlPanelSettingsPrefersProfilesOverLegacyACPFields(t *testing.T) {
	root := t.TempDir()
	settingsPath := filepath.Join(root, "control-panel-settings.json")
	command := filepath.Join(root, "zcode.exe")
	content, err := json.Marshal(map[string]any{
		"port": 8765, "log_level": "info", "acp_enabled": true,
		"acp_profiles":        []map[string]any{{"id": "zcode", "display_name": "ZCode", "kind": "custom", "command": command, "enabled": true}},
		"acp_default_profile": "zcode", "acp_agent": "custom", "acp_command": `C:\legacy.exe`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	settings, err := loadControlPanelSettings(root, 8765)
	if err != nil {
		t.Fatalf("loadControlPanelSettings() error = %v", err)
	}
	if settings.ACPDefaultProfile != "zcode" || len(settings.ACPProfiles) != 1 || settings.ACPProfiles[0].ID != "zcode" {
		t.Fatalf("profile config did not win over legacy fields: %#v", settings)
	}
	if settings.ACPProfiles[0].DisplayName != "ZCode" {
		t.Fatalf("profile display name = %q", settings.ACPProfiles[0].DisplayName)
	}
}

func TestPlatformPrepareCoreEnvironmentRecoversCorruptGeneratedCredentialsConsistently(t *testing.T) {
	root := t.TempDir()
	for _, name := range append(append([]string(nil), managedCoreEnvironment...), "AGENTDOCK_RUNTIME_ROOT") {
		t.Setenv(name, os.Getenv(name))
	}

	manifest := Manifest{
		SchemaVersion:   SchemaVersion,
		InstallRoot:     root,
		AgentDockBinary: filepath.Join(root, "bin", "agentdock.exe"),
		Host:            "127.0.0.1",
		Port:            18765,
		LocalMCPURL:     "http://127.0.0.1:18765/mcp",
		TunnelMode:      "none",
		InstallChannel:  "test",
	}
	if err := Save(filepath.Join(root, "runtime.json"), manifest); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "server-url.txt"), []byte("https://agentdock.example"), 0o600); err != nil {
		t.Fatal(err)
	}

	garbage := base64.StdEncoding.EncodeToString([]byte("garbage-not-a-dpapi-blob"))
	credentials := []struct {
		path    string
		entropy string
		envName string
		length  int
	}{
		{path: "auth-token.dpapi", entropy: "agentdock.startup.v1", envName: "AGENTDOCK_AUTH_TOKEN", length: 64},
		{path: "oauth-password.dpapi", entropy: "agentdock.oauth.password.v1", envName: "AGENTDOCK_OAUTH_PASSWORD", length: 24},
		{path: "oauth-token-secret.dpapi", entropy: "agentdock.oauth.secret.v1", envName: "AGENTDOCK_OAUTH_TOKEN_SECRET", length: 64},
	}
	for _, credential := range credentials {
		if err := os.WriteFile(filepath.Join(root, credential.path), []byte(garbage), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := platformPrepareCoreEnvironment(root); err != nil {
		t.Fatalf("platformPrepareCoreEnvironment() error = %v", err)
	}
	for _, credential := range credentials {
		persisted, err := readProtectedText(filepath.Join(root, credential.path), credential.entropy)
		if err != nil {
			t.Fatalf("readProtectedText(%s) error = %v", credential.path, err)
		}
		if len(persisted) != credential.length {
			t.Fatalf("%s plaintext length = %d, want %d", credential.path, len(persisted), credential.length)
		}
		if runtimeValue := os.Getenv(credential.envName); runtimeValue != persisted {
			t.Fatalf("%s runtime value differs from persisted DPAPI value", credential.envName)
		}
		backups, err := filepath.Glob(filepath.Join(root, credential.path+".unreadable-*.bak"))
		if err != nil {
			t.Fatal(err)
		}
		if len(backups) != 1 {
			t.Fatalf("%s unreadable backup count = %d, want 1", credential.path, len(backups))
		}
		backupData, err := os.ReadFile(backups[0])
		if err != nil {
			t.Fatal(err)
		}
		if string(backupData) != garbage {
			t.Fatalf("%s unreadable backup did not preserve original ciphertext", credential.path)
		}
	}
	if got := os.Getenv("AGENTDOCK_OAUTH_ENABLED"); got != "true" {
		t.Fatalf("AGENTDOCK_OAUTH_ENABLED = %q, want true", got)
	}
	if got := os.Getenv("AGENTDOCK_SERVER_URL"); got != "https://agentdock.example" {
		t.Fatalf("AGENTDOCK_SERVER_URL = %q", got)
	}
}

func TestEffectiveACPMaxPrompts(t *testing.T) {
	cases := []struct {
		name       string
		configured int
		inherited  string
		want       string
	}{
		{name: "控制面板保存的值优先于宿主机环境变量", configured: 6, inherited: "3", want: "6"},
		{name: "设置文件没有该字段时保留宿主机环境变量", inherited: " 3 ", want: "3"},
		{name: "非法的宿主机值原样交给 Core 启动时拒绝", inherited: "99", want: "99"},
		{name: "都没有时不写入，由 Core 使用默认值", want: ""},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := effectiveACPMaxPrompts(test.configured, test.inherited); got != test.want {
				t.Fatalf("effectiveACPMaxPrompts(%d, %q) = %q, want %q", test.configured, test.inherited, got, test.want)
			}
		})
	}
}

func TestLoadControlPanelSettingsACPMaxConcurrentPrompts(t *testing.T) {
	load := func(t *testing.T, content string) (controlPanelSettings, error) {
		t.Helper()
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "control-panel-settings.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadControlPanelSettings(root, 8765)
	}

	// 旧版本升级留下的设置文件没有该字段：保持 0，让启动流程回落到宿主机环境变量或 Core 默认值 5。
	settings, err := load(t, `{"port":8765,"log_level":"info","acp_enabled":false}`)
	if err != nil {
		t.Fatalf("旧设置文件应该可以加载: %v", err)
	}
	if settings.ACPMaxConcurrentPrompts != 0 {
		t.Fatalf("缺少字段时 ACPMaxConcurrentPrompts = %d, want 0", settings.ACPMaxConcurrentPrompts)
	}

	for _, value := range []string{"1", "8"} {
		settings, err := load(t, `{"port":8765,"log_level":"info","acp_max_concurrent_prompts":`+value+`}`)
		if err != nil {
			t.Fatalf("边界值 %s 应该合法: %v", value, err)
		}
		if strconv.Itoa(settings.ACPMaxConcurrentPrompts) != value {
			t.Fatalf("ACPMaxConcurrentPrompts = %d, want %s", settings.ACPMaxConcurrentPrompts, value)
		}
	}

	for _, value := range []string{"-1", "9", "11", "100"} {
		if _, err := load(t, `{"port":8765,"log_level":"info","acp_max_concurrent_prompts":`+value+`}`); err == nil {
			t.Fatalf("越界的 acp_max_concurrent_prompts=%s 被接受", value)
		}
	}
}

func TestPlatformPrepareCoreEnvironmentInjectsACPMaxConcurrentPrompts(t *testing.T) {
	const envName = "AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS"
	cases := []struct {
		name         string
		settingsJSON string
		hostValue    string
		wantValue    string // 空串表示不写入，由 Core 使用默认值 5
	}{
		{name: "旧设置文件且宿主机无值时不写入", settingsJSON: `{"port":18765,"log_level":"info"}`, wantValue: ""},
		{name: "旧设置文件时保留宿主机显式值", settingsJSON: `{"port":18765,"log_level":"info"}`, hostValue: "3", wantValue: "3"},
		{name: "控制面板保存的值覆盖宿主机值", settingsJSON: `{"port":18765,"log_level":"info","acp_max_concurrent_prompts":6}`, hostValue: "3", wantValue: "6"},
		{name: "控制面板保存的值写入 Core 环境", settingsJSON: `{"port":18765,"log_level":"info","acp_max_concurrent_prompts":8}`, wantValue: "8"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range append(append([]string(nil), managedCoreEnvironment...), "AGENTDOCK_RUNTIME_ROOT") {
				t.Setenv(name, os.Getenv(name))
			}
			manifest := Manifest{
				SchemaVersion:   SchemaVersion,
				InstallRoot:     root,
				AgentDockBinary: filepath.Join(root, "bin", "agentdock.exe"),
				Host:            "127.0.0.1",
				Port:            18765,
				LocalMCPURL:     "http://127.0.0.1:18765/mcp",
				TunnelMode:      "none",
				InstallChannel:  "test",
			}
			if err := Save(filepath.Join(root, "runtime.json"), manifest); err != nil {
				t.Fatalf("Save() error = %v", err)
			}
			if err := os.WriteFile(filepath.Join(root, "control-panel-settings.json"), []byte(test.settingsJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			os.Unsetenv(envName)
			if test.hostValue != "" {
				t.Setenv(envName, test.hostValue)
			}

			if err := platformPrepareCoreEnvironment(root); err != nil {
				t.Fatalf("platformPrepareCoreEnvironment() error = %v", err)
			}
			got, present := os.LookupEnv(envName)
			if test.wantValue == "" && present {
				t.Fatalf("%s = %q，期望不写入", envName, got)
			}
			if test.wantValue != "" && got != test.wantValue {
				t.Fatalf("%s = %q, want %q", envName, got, test.wantValue)
			}
		})
	}
}
