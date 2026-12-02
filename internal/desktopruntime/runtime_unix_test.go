//go:build darwin || linux

package desktopruntime

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDarwinExecutableFromAppBundle(t *testing.T) {
	if !darwinExecutableFromAppBundle("/Applications/AgentDock.app/Contents/Helpers/agentdock") {
		t.Fatal("App Helper must be treated as SMAppService install")
	}
	if !darwinExecutableFromAppBundle(`/Applications/AgentDock.app/Contents/MacOS/AgentDock`) {
		t.Fatal("App executable must be treated as SMAppService install")
	}
	if darwinExecutableFromAppBundle(filepath.Join("/Users/me", ".local", "bin", "agentdock")) {
		t.Fatal("CLI binary must not be treated as App Bundle")
	}
}

func TestLoadUnixRuntimeCLIUsesLaunchAgentLabels(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("CLI vs App Bundle dispatch is Darwin-only")
	}
	root := t.TempDir()
	manifest, _, err := loadUnixRuntime(root)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.ServiceManager != "launchd" {
		t.Fatalf("test binary is not an App Bundle, manager=%s", manifest.ServiceManager)
	}
	if manifest.ServiceName != "com.uvwt.agentdock" || manifest.TunnelServiceName != "com.uvwt.agentdock.cloudflared" {
		t.Fatalf("CLI labels=%s %s", manifest.ServiceName, manifest.TunnelServiceName)
	}
}

func TestPlatformPrepareCoreEnvironmentACPMaxConcurrentPrompts(t *testing.T) {
	const envName = "AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS"
	cases := []struct {
		name      string
		envFile   string
		hostValue string
		wantValue string // 空串表示未设置，由 Core 使用默认值 5
	}{
		{name: "环境文件缺少并发键且宿主机无值时不写入", envFile: "AGENTDOCK_PORT=18765\n", wantValue: ""},
		{name: "环境文件缺少并发键时保留宿主机显式值", envFile: "AGENTDOCK_PORT=18765\n", hostValue: "7", wantValue: "7"},
		{name: "环境文件显式配置覆盖宿主机值", envFile: "AGENTDOCK_PORT=18765\nAGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS=10\n", hostValue: "3", wantValue: "10"},
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("AGENTDOCK_PORT", os.Getenv("AGENTDOCK_PORT"))
			t.Setenv("AGENTDOCK_RUNTIME_ROOT", os.Getenv("AGENTDOCK_RUNTIME_ROOT"))
			t.Setenv(envName, os.Getenv(envName))

			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "agentdock.env"), []byte(tc.envFile), 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Unsetenv(envName)
			if tc.hostValue != "" {
				t.Setenv(envName, tc.hostValue)
			}

			if err := platformPrepareCoreEnvironment(root); err != nil {
				t.Fatalf("platformPrepareCoreEnvironment() error = %v", err)
			}
			got, present := os.LookupEnv(envName)
			if tc.wantValue == "" && present {
				t.Fatalf("%s = %q，期望保持未设置", envName, got)
			}
			if tc.wantValue != "" && got != tc.wantValue {
				t.Fatalf("%s = %q，期望 %q", envName, got, tc.wantValue)
			}
		})
	}
}
