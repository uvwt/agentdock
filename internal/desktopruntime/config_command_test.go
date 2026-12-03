package desktopruntime

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	agentconfig "github.com/uvwt/agentdock/internal/config"
)

func TestValidateConfigUpdate(t *testing.T) {
	valid := ConfigUpdateRequest{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info"}
	if err := validateConfigUpdate(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	validCDP := valid
	validCDP.BrowserCDPURL = "http://browser.internal:9222"
	if err := validateConfigUpdate(validCDP); err != nil {
		t.Fatalf("valid CDP config rejected: %v", err)
	}

	validBuiltinACP := valid
	validBuiltinACP.ACPEnabled = true
	validBuiltinACP.ACPDefaultProfile = "grok"
	validBuiltinACP.ACPProfiles = []agentconfig.ACPProfile{{ID: "grok", Kind: "grok", Enabled: true}}
	if err := validateConfigUpdate(validBuiltinACP); err != nil {
		t.Fatalf("valid builtin ACP config rejected: %v", err)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	validProfiles := valid
	validProfiles.ACPEnabled = true
	validProfiles.ACPDefaultProfile = "zcode"
	validProfiles.ACPProfiles = []agentconfig.ACPProfile{
		{ID: "codex", Kind: "codex", Command: executable, Enabled: true},
		{ID: "zcode", Kind: "custom", Command: executable, Enabled: true},
		{ID: "agy", Kind: "custom", Command: executable, Enabled: true},
	}
	if err := validateConfigUpdate(validProfiles); err != nil {
		t.Fatalf("valid ACP profiles rejected: %v", err)
	}

	invalidBuiltinProfile := validProfiles
	invalidBuiltinProfile.ACPProfiles = append([]agentconfig.ACPProfile(nil), validProfiles.ACPProfiles...)
	invalidBuiltinProfile.ACPProfiles[0].ID = "codex-work"
	if err := validateConfigUpdate(invalidBuiltinProfile); err == nil {
		t.Fatal("renamed built-in ACP profile was accepted")
	}

	invalidDefaultProfile := validProfiles
	invalidDefaultProfile.ACPDefaultProfile = "missing"
	if err := validateConfigUpdate(invalidDefaultProfile); err == nil {
		t.Fatal("missing default ACP profile was accepted")
	}

	invalidProfileID := validProfiles
	invalidProfileID.ACPProfiles = append([]agentconfig.ACPProfile(nil), validProfiles.ACPProfiles...)
	invalidProfileID.ACPProfiles[1].ID = "中文"
	if err := validateConfigUpdate(invalidProfileID); err == nil {
		t.Fatal("non-ASCII ACP profile id was accepted")
	}

	validTTL := valid
	validTTL.OAuthAccessTokenTTL = "30d"
	if err := validateConfigUpdate(validTTL); err != nil {
		t.Fatalf("valid OAuth access token TTL rejected: %v", err)
	}
	validNeverTTL := valid
	validNeverTTL.OAuthAccessTokenTTL = "never"
	if err := validateConfigUpdate(validNeverTTL); err != nil {
		t.Fatalf("valid never-expiring OAuth access token TTL rejected: %v", err)
	}

	// 0 表示未配置（继承环境变量或 Core 默认值 5），1 与 8 是合法边界。
	for _, value := range []int{0, 1, 5, 8} {
		request := valid
		request.ACPMaxConcurrentPrompts = value
		if err := validateConfigUpdate(request); err != nil {
			t.Fatalf("ACP 最大并发 %d 应该合法: %v", value, err)
		}
	}

	cases := []ConfigUpdateRequest{
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", ACPMaxConcurrentPrompts: 11},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", ACPMaxConcurrentPrompts: -1},
		{Port: 8765, LogLevel: "info"},
		{RuntimeRoot: "runtime", Port: 0, LogLevel: "info"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "verbose"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", BrowserCDPURL: "file:///tmp/cdp"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", BrowserCDPURL: "http://user:pass@browser.internal:9222"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", BrowserCDPURL: "http://browser.internal:9222/#fragment"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", ACPEnabled: true},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", ACPEnabled: true, ACPProfiles: []agentconfig.ACPProfile{{ID: "other", Kind: "other", Enabled: true}}},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", ACPEnabled: true, ACPProfiles: []agentconfig.ACPProfile{{ID: "custom", Kind: "custom", Enabled: true}}, ACPDefaultProfile: "custom"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", OAuthAccessTokenTTL: "59s"},
		{RuntimeRoot: "runtime", Port: 8765, LogLevel: "info", OAuthAccessTokenTTL: "1000000d"},
	}
	for _, request := range cases {
		if err := validateConfigUpdate(request); err == nil {
			t.Fatalf("invalid config accepted: %#v", request)
		}
	}
}

func TestRunConfigCommandRejectsOutOfRangeACPMaxConcurrentPrompts(t *testing.T) {
	for _, value := range []string{"-1", "9", "11"} {
		t.Run(value, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := RunConfigCommand(context.Background(), []string{
				"update",
				"--runtime-root", t.TempDir(),
				"--port", "8765",
				"--log-level", "info",
				"--acp-max-concurrent-prompts", value,
			}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("越界参数 --acp-max-concurrent-prompts=%s 被接受", value)
			}
			if !strings.Contains(err.Error(), "1 到 8") {
				t.Fatalf("错误信息应说明 1 到 8 范围，实际: %v", err)
			}
		})
	}
}
