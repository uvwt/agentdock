//go:build windows

package desktopruntime

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	agentconfig "github.com/uvwt/agentdock/internal/config"
	"github.com/uvwt/agentdock/internal/fs/processlock"
	"github.com/uvwt/agentdock/internal/updateengine"
	"golang.org/x/sys/windows/registry"
)

// isolateWindowsRunKey 把开机自启用到的 HKCU Run 键换成一次性测试键，绝不碰真实自启项。
func isolateWindowsRunKey(t *testing.T) {
	t.Helper()
	original := windowsRunKeyPath
	windowsRunKeyPath = `Software\AgentDockTest\Run-` + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.CURRENT_USER, windowsRunKeyPath)
		windowsRunKeyPath = original
	})
}

func namedTunnelReviewFixture(t *testing.T, port int) (string, Manifest, tunnelRuntime) {
	t.Helper()
	isolateWindowsRunKey(t)
	root := t.TempDir()
	manifest := Manifest{
		SchemaVersion:   SchemaVersion,
		AgentDockBinary: filepath.Join(root, "bin", "agentdock.exe"),
		TrayBinary:      filepath.Join(root, "bin", "agentdock-tray.exe"),
		Host:            "127.0.0.1",
		Port:            port,
		LocalMCPURL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
		TunnelMode:      "named",
		PublicURL:       "https://tunnel.example.invalid",
	}
	if err := Save(filepath.Join(root, "runtime.json"), manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cloudflared-mode.txt"), []byte("named\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeText(filepath.Join(root, "named-server-url.txt"), "https://tunnel.example.invalid"); err != nil {
		t.Fatal(err)
	}
	runtime, err := loadTunnelRuntime(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.manifest.TrayBinary == "" {
		runtime.manifest.TrayBinary = manifest.TrayBinary
	}
	return root, manifest, runtime
}

func namedTunnelIntentPath(root string) string {
	return filepath.Join(root, "named-tunnel-intent.txt")
}

// 旧安装只有 HKCU Run 启动项、没有意图文件：要能识别成开启并幂等迁移成意图文件，
// 同时把那条已经被新机制接管的 Run 值退休掉。
func TestLegacyNamedTunnelRunEntryMigratesIdempotently(t *testing.T) {
	root, manifest, runtime := namedTunnelReviewFixture(t, 28765)
	command, err := tunnelStartupCommand(manifest, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := setRunValue("AgentDockCloudflared", command); err != nil {
		t.Fatal(err)
	}

	if intent, err := namedTunnelIntent(runtime); err != nil || intent != tunnelRunEnabled {
		t.Fatalf("旧版 Run 启动项应识别为开启: intent=%q err=%v", intent, err)
	}
	if enabled, err := tunnelAutostartEnabled(runtime); err != nil || !enabled {
		t.Fatalf("旧版 Run 启动项应报开机自启开启: enabled=%v err=%v", enabled, err)
	}

	if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunEnabled {
		t.Fatalf("迁移后意图 = %q err=%v，期望 enabled", intent, err)
	}
	if value, err := readRunValue("AgentDockCloudflared"); err != nil || value != "" {
		t.Fatalf("迁移后本安装的旧 Run 值应已退休: value=%q err=%v", value, err)
	}

	// 再迁一次不会破坏已经落盘的选择。
	if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunEnabled {
		t.Fatalf("重复迁移后意图 = %q err=%v", intent, err)
	}
}

// 已经有明确意图时，迁移不能拿残留的 Run 值覆盖用户选择；尤其不能把禁用误判成开启。
func TestLegacyMigrationPrefersExplicitIntent(t *testing.T) {
	root, manifest, runtime := namedTunnelReviewFixture(t, 28765)
	command, err := tunnelStartupCommand(manifest, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := setRunValue("AgentDockCloudflared", command); err != nil {
		t.Fatal(err)
	}
	if err := writeNamedTunnelIntent(runtime, tunnelRunDisabled); err != nil {
		t.Fatal(err)
	}

	if intent, err := namedTunnelIntent(runtime); err != nil || intent != tunnelRunDisabled {
		t.Fatalf("已有禁用意图被 Run 值覆盖: intent=%q err=%v", intent, err)
	}
	if enabled, err := tunnelAutostartEnabled(runtime); err != nil || enabled {
		t.Fatalf("禁用状态被误判: enabled=%v err=%v", enabled, err)
	}
	if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunDisabled {
		t.Fatalf("迁移改写了明确意图: intent=%q err=%v", intent, err)
	}
}

// 其他安装的 Run 值、无法识别的命令、缺少启动参数的命令都不算当前安装的开启，
// 也不会被迁移删掉。
func TestLegacyMigrationIgnoresForeignOrUnknownRunEntries(t *testing.T) {
	otherRoot := filepath.Join(t.TempDir(), "OtherInstall")
	otherManifest := Manifest{
		AgentDockBinary: filepath.Join(otherRoot, "bin", "agentdock.exe"),
		TrayBinary:      filepath.Join(otherRoot, "bin", "agentdock-tray.exe"),
	}
	otherCommand, err := tunnelStartupCommand(otherManifest, otherRoot)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		command func(root string, manifest Manifest) string
	}{
		{
			name:    "other-install",
			command: func(string, Manifest) string { return otherCommand },
		},
		{
			name: "other-runtime-root",
			command: func(root string, manifest Manifest) string {
				return quoteWindowsArgument(manifest.TrayBinary) + " --start-tunnel --runtime-root " + quoteWindowsArgument(otherRoot)
			},
		},
		{
			name: "unknown-command",
			command: func(string, Manifest) string {
				return `"C:\Program Files\Vendor\other.exe" --background`
			},
		},
		{
			name: "not-a-tunnel-command",
			command: func(root string, manifest Manifest) string {
				return quoteWindowsArgument(manifest.TrayBinary) + " --runtime-root " + quoteWindowsArgument(root)
			},
		},
		{
			name: "foreign-binary-in-our-root",
			command: func(root string, manifest Manifest) string {
				return quoteWindowsArgument(filepath.Join(root, "bin", "other.exe")) + " --start-tunnel --runtime-root " + quoteWindowsArgument(root)
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			root, manifest, runtime := namedTunnelReviewFixture(t, 28765)
			command := testCase.command(root, manifest)
			if err := setRunValue("AgentDockCloudflared", command); err != nil {
				t.Fatal(err)
			}
			if intent, err := namedTunnelIntent(runtime); err != nil || intent == tunnelRunEnabled {
				t.Fatalf("不属于当前安装的启动项被当成开启: intent=%q err=%v", intent, err)
			}
			if enabled, err := tunnelAutostartEnabled(runtime); err != nil || enabled {
				t.Fatalf("不属于当前安装的启动项被当成开机自启: enabled=%v err=%v", enabled, err)
			}
			if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(namedTunnelIntentPath(root)); !os.IsNotExist(err) {
				t.Fatalf("不属于当前安装的启动项不应被迁移成意图文件: %v", err)
			}
			if value, err := readRunValue("AgentDockCloudflared"); err != nil || value != command {
				t.Fatalf("不属于当前安装的 Run 值被改动了: value=%q err=%v", value, err)
			}
		})
	}

	// 没有 Run 值就是关闭：不能被当成开启，也不会凭空造出意图文件。
	t.Run("no-run-entry", func(t *testing.T) {
		root, _, runtime := namedTunnelReviewFixture(t, 28765)
		if intent, err := namedTunnelIntent(runtime); err != nil || intent == tunnelRunEnabled {
			t.Fatalf("缺少启动项被当成开启: intent=%q err=%v", intent, err)
		}
		if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(namedTunnelIntentPath(root)); !os.IsNotExist(err) {
			t.Fatalf("缺少启动项不应生成意图文件: %v", err)
		}
	})
}

// 迁移必须等安装/更新事务彻底结束（事务锁空闲且 active generation 已提交）再落盘，
// 否则更新回滚到只认 Run 的旧版本时会丢掉开机自启。
func TestLegacyMigrationWaitsForIdleUpdateTransaction(t *testing.T) {
	ctx := context.Background()
	root, manifest, _ := namedTunnelReviewFixture(t, 28765)
	command, err := tunnelStartupCommand(manifest, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := setRunValue("AgentDockCloudflared", command); err != nil {
		t.Fatal(err)
	}

	lease, err := processlock.Acquire(ctx, filepath.Join(root, "install", "transaction.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyNamedTunnelStartupWhenIdle(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(namedTunnelIntentPath(root)); !os.IsNotExist(err) {
		t.Fatalf("安装事务进行中不应迁移: %v", err)
	}
	if value, err := readRunValue("AgentDockCloudflared"); err != nil || value != command {
		t.Fatalf("安装事务进行中不应删 Run 值: value=%q err=%v", value, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}

	// 事务锁空了、但 active generation 还停在试用态（可能被回滚）：仍然不能迁移。
	store, err := updateengine.NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteActive(updateengine.ActiveVersion{
		SchemaVersion:   updateengine.SchemaVersion,
		ActiveVersion:   "v0.9.1",
		FallbackVersion: "v0.9.0",
		State:           updateengine.StateTrial,
		TransactionID:   "test-transaction",
	}); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyNamedTunnelStartupWhenIdle(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(namedTunnelIntentPath(root)); !os.IsNotExist(err) {
		t.Fatalf("更新试用期不应迁移: %v", err)
	}

	if err := store.WriteActive(updateengine.ActiveVersion{
		SchemaVersion: updateengine.SchemaVersion,
		ActiveVersion: "v0.9.1",
		State:         updateengine.StateCommitted,
	}); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyNamedTunnelStartupWhenIdle(ctx, root); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(tunnelRuntime{root: root}); err != nil || intent != tunnelRunEnabled {
		t.Fatalf("事务空闲后应完成迁移: intent=%q err=%v", intent, err)
	}
	if value, err := readRunValue("AgentDockCloudflared"); err != nil || value != "" {
		t.Fatalf("事务空闲迁移后旧 Run 值应退休: value=%q err=%v", value, err)
	}
}

// Quick Tunnel 只认 Run 启动项，迁移不能给它写 Named 意图文件，也不能把它误判成关闭。
func TestLegacyMigrationLeavesQuickTunnelAlone(t *testing.T) {
	root, manifest, runtime := namedTunnelReviewFixture(t, 28765)
	runtime.mode = "quick"
	command, err := tunnelStartupCommand(manifest, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := setRunValue("AgentDockCloudflared", command); err != nil {
		t.Fatal(err)
	}
	if enabled, err := tunnelAutostartEnabled(runtime); err != nil || !enabled {
		t.Fatalf("Quick Tunnel 的 Run 启动项应视为开启: enabled=%v err=%v", enabled, err)
	}
	if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(namedTunnelIntentPath(root)); !os.IsNotExist(err) {
		t.Fatalf("Quick Tunnel 不应被写成 Named 意图: %v", err)
	}
	if value, err := readRunValue("AgentDockCloudflared"); err != nil || value != command {
		t.Fatalf("Quick Tunnel 的 Run 值被迁移删掉了: value=%q err=%v", value, err)
	}
	if err := setTunnelAutostart(runtime, false); err != nil {
		t.Fatal(err)
	}
	if value, err := readRunValue("AgentDockCloudflared"); err != nil || value != "" {
		t.Fatalf("关闭 Quick Tunnel 自启后本安装 Run 值应被清理: value=%q err=%v", value, err)
	}
}

// 用户主动启动、手动停止、关闭开机自启三种意图之间的转换规则。
func TestNamedTunnelIntentTransitions(t *testing.T) {
	ctx := context.Background()
	root, _, runtime := namedTunnelReviewFixture(t, 28765)

	if err := platformSetTunnelAutostart(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunDisabled {
		t.Fatalf("关闭自启后意图 = %q err=%v", intent, err)
	}
	// 关闭开机自启后用户手动启动：只是一次性运行，不能悄悄重新打开开机自启。
	if err := prepareNamedTunnelUserStart(runtime); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunDisabled {
		t.Fatalf("手动启动改写了关闭自启的意图: intent=%q err=%v", intent, err)
	}

	if err := platformSetTunnelAutostart(ctx, root, true); err != nil {
		t.Fatal(err)
	}
	// 手动停止：记成 stopped，用户之后主动启动可以恢复自动恢复。
	if err := pauseNamedTunnel(runtime); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunStopped {
		t.Fatalf("手动停止后意图 = %q err=%v", intent, err)
	}
	if err := prepareNamedTunnelUserStart(runtime); err != nil {
		t.Fatal(err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunEnabled {
		t.Fatalf("手动停止后用户主动启动应恢复开启: intent=%q err=%v", intent, err)
	}
}

// 保存设置成功或失败回滚，都不能把用户手动停止的固定域名隧道重新打开或改写意图。
func TestConfigUpdateKeepsManuallyStoppedTunnelClosed(t *testing.T) {
	for _, failure := range []bool{false, true} {
		name := "saved"
		if failure {
			name = "rollback"
		}
		t.Run(name, func(t *testing.T) {
			status := http.StatusOK
			if failure {
				status = http.StatusInternalServerError
			}
			health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer health.Close()
			_, portText, err := net.SplitHostPort(health.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(portText)
			if err != nil {
				t.Fatal(err)
			}

			root, _, runtime := namedTunnelReviewFixture(t, port)
			if err := writeNamedTunnelIntent(runtime, tunnelRunStopped); err != nil {
				t.Fatal(err)
			}
			request := ConfigUpdateRequest{
				RuntimeRoot: root,
				Port:        port,
				LogLevel:    "info",
				MCPAppsMode: agentconfig.MCPAppsModeFull,
			}
			updateErr := platformUpdateConfig(context.Background(), request)
			if failure && updateErr == nil {
				t.Fatal("Core 重启失败时保存设置应返回错误")
			}
			if !failure && updateErr != nil {
				t.Fatalf("保存设置失败: %v", updateErr)
			}

			if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunStopped {
				t.Fatalf("保存/回滚改写了手动停止的意图: intent=%q err=%v", intent, err)
			}
			if _, err := os.Stat(filepath.Join(root, tunnelSupervisorLaunchPIDFile)); !os.IsNotExist(err) {
				t.Fatalf("保存/回滚拉起了 supervisor: %v", err)
			}
			if owner, err := activeTunnelSupervisorPIDForRuntime(root, runtime.manifest); err != nil || owner != 0 {
				t.Fatalf("保存/回滚后出现 supervisor: owner=%d err=%v", owner, err)
			}
		})
	}
}

// restoreTunnelAfterCoreRestart 只恢复「保存前确实在运行」的隧道，而且不改运行意图。
func TestRestoreTunnelAfterCoreRestartHonorsWasActive(t *testing.T) {
	ctx := context.Background()
	root, _, runtime := namedTunnelReviewFixture(t, 28765)
	if err := writeNamedTunnelIntent(runtime, tunnelRunStopped); err != nil {
		t.Fatal(err)
	}
	active, err := tunnelActive(runtime)
	if err != nil || active {
		t.Fatalf("没有 supervisor 也没有 cloudflared 的隧道不应算在运行: active=%v err=%v", active, err)
	}
	if err := restoreTunnelAfterCoreRestart(ctx, runtime, active); err != nil {
		t.Fatalf("本来就没在运行的隧道不应被重启: %v", err)
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunStopped {
		t.Fatalf("恢复逻辑改写了意图: intent=%q err=%v", intent, err)
	}
	if _, err := os.Stat(filepath.Join(root, tunnelSupervisorLaunchPIDFile)); !os.IsNotExist(err) {
		t.Fatalf("本来就没在运行的隧道被拉起了 supervisor: %v", err)
	}
	// 保存前确实在运行时才会走启动路径；这里组件未安装，启动必然失败，但足以证明它尝试过。
	if err := restoreTunnelAfterCoreRestart(ctx, runtime, true); err == nil {
		t.Fatal("保存前在运行的隧道在 Core 重启后应被恢复")
	}
	if intent, err := readNamedTunnelIntent(runtime); err != nil || intent != tunnelRunStopped {
		t.Fatalf("恢复运行改写了意图: intent=%q err=%v", intent, err)
	}
}
