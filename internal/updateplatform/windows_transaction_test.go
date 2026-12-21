//go:build windows

package updateplatform

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/uvwt/agentdock/internal/desktopruntime"
	"github.com/uvwt/agentdock/internal/updateengine"
)

// 事务测试会把测试二进制自己复制成 stable shim 和 generation Core 的替身。
// 这些子进程只需要立刻以 0 退出，不能真的把测试再跑一遍。
const transactionTestHelperEnv = "AGENTDOCK_UPDATE_TRANSACTION_TEST_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(transactionTestHelperEnv) == "1" {
		simulateManualTunnelStartEntry()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// 测试替身把测试二进制自己当成托盘/stable shim 用。真实的托盘 --start-tunnel 会走
// WinUI helper -> `agentdock tunnel start` -> prepareNamedTunnelUserStart，把 stopped
// 恢复成 enabled 并拉起隧道。这里只复现这条路径对运行意图的影响，并落下标记文件，
// 用来证明升级/回滚收尾没有借用这个「手动启动」入口。
func simulateManualTunnelStartEntry() {
	arguments := os.Args
	for index, argument := range arguments {
		if argument != "--start-tunnel" {
			continue
		}
		for flag := index + 1; flag+1 < len(arguments); flag++ {
			if arguments[flag] != "--runtime-root" {
				continue
			}
			root := arguments[flag+1]
			_ = os.WriteFile(filepath.Join(root, "named-tunnel-intent.txt"), []byte("enabled"), 0o600)
			_ = os.WriteFile(filepath.Join(root, "manual-tunnel-start-invoked.txt"), []byte("start-tunnel\n"), 0o600)
		}
	}
}

func writeTransactionStub(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("stub\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func copyTestExecutable(t *testing.T, path string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatalf("读取测试二进制失败: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatalf("写入测试二进制替身失败 (%s): %v", path, err)
	}
}

func transactionTestFixture(t *testing.T, intent string) (string, updateengine.Transaction) {
	t.Helper()
	root := t.TempDir()
	layout, err := updateengine.NewWindowsLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	versions := []string{"1.0.0", "1.1.0"}
	for _, version := range versions {
		generation := layout.GenerationDir(version)
		copyTestExecutable(t, layout.GenerationCore(version))
		writeTransactionStub(t, layout.GenerationTray(version))
		writeTransactionStub(t, layout.GenerationArbiter(version))
		writeTransactionStub(t, filepath.Join(generation, "wsl-helper", "manifest.json"))
		writeTransactionStub(t, filepath.Join(generation, "wsl-helper", "agentdock-wsl-helper-linux-amd64"))
		writeTransactionStub(t, filepath.Join(generation, "wsl-helper", "agentdock-wsl-helper-linux-arm64"))
	}
	copyTestExecutable(t, layout.CoreShim())
	copyTestExecutable(t, layout.TrayShim())

	manifest := desktopruntime.Manifest{
		SchemaVersion:   desktopruntime.SchemaVersion,
		AgentDockBinary: layout.CoreShim(),
		TrayBinary:      layout.TrayShim(),
		Host:            "127.0.0.1",
		Port:            28941,
		LocalMCPURL:     "http://127.0.0.1:28941/mcp",
		TunnelMode:      "named",
		PublicURL:       "https://tunnel.example.invalid",
	}
	if err := desktopruntime.Save(filepath.Join(root, "runtime.json"), manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cloudflared-mode.txt"), []byte("named\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "named-server-url.txt"), []byte("https://tunnel.example.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "named-tunnel-intent.txt"), []byte(intent), 0o600); err != nil {
		t.Fatal(err)
	}

	return root, updateengine.Transaction{
		SchemaVersion: updateengine.SchemaVersion,
		TransactionID: "tx-transaction-test",
		Platform:      "windows",
		SourceVersion: "1.0.0",
		TargetVersion: "1.1.0",
		State:         updateengine.StateTrial,
		Windows: &updateengine.WindowsPlan{
			InstallRoot:      root,
			SourceGeneration: layout.GenerationDir("1.0.0"),
			TargetGeneration: layout.GenerationDir("1.1.0"),
			TunnelWasRunning: true,
		},
	}
}

func transactionTestLaunchAttempted(t *testing.T, root string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(root, "tunnel-supervisor-launch.pid"))
	return err == nil
}

// 托盘替身是脱离父进程启动的，给它一小段时间把「手动启动入口被调用」的标记落下来，
// 避免在旧实现上因为竞态而误判成通过。
func transactionTestManualStartInvoked(t *testing.T, root string) bool {
	t.Helper()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		if _, err := os.Stat(filepath.Join(root, "manual-tunnel-start-invoked.txt")); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 升级事务完整跑完（trial 停止隧道、切 active、提交）后，恢复动作必须按用户当前的
// 运行意图决定是否拉起隧道：升级期间点过停止就不许重新打开，也不许改写意图。
func TestUpdateCommitRespectsTunnelIntent(t *testing.T) {
	for _, test := range []struct {
		name       string
		intent     string
		wantLaunch bool
	}{
		{name: "stopped_during_upgrade", intent: "stopped"},
		{name: "enabled_keeps_recovery", intent: "enabled", wantLaunch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(transactionTestHelperEnv, "1")
			root, transaction := transactionTestFixture(t, test.intent)
			driver, err := NewWindowsDriver(root)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := driver.PrepareTrial(ctx, transaction); err != nil {
				t.Fatalf("升级 trial 阶段失败: %v", err)
			}
			if err := driver.Commit(ctx, transaction); err != nil {
				t.Fatalf("升级提交阶段失败: %v", err)
			}

			if launched := transactionTestLaunchAttempted(t, root); launched != test.wantLaunch {
				t.Fatalf("意图 %q 提交后拉起了隧道 = %v，期望 %v", test.intent, launched, test.wantLaunch)
			}
			if transactionTestManualStartInvoked(t, root) {
				t.Fatal("升级提交借用了手动启动入口，会把手动停止的隧道重新打开")
			}
			data, err := os.ReadFile(filepath.Join(root, "named-tunnel-intent.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(data); got != test.intent {
				t.Fatalf("事务收尾改写了运行意图: %q -> %q", test.intent, got)
			}
			store, err := updateengine.NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			active, err := store.ReadActive()
			if err != nil {
				t.Fatal(err)
			}
			if active.State != updateengine.StateCommitted || active.ActiveVersion != transaction.TargetVersion {
				t.Fatalf("active pointer = %s/%s，期望 committed/%s", active.State, active.ActiveVersion, transaction.TargetVersion)
			}
		})
	}
}

// 回滚回旧 generation 之后同样只按当前意图恢复：升级期间点过停止就保持关闭。
func TestUpdateRollbackRespectsTunnelIntent(t *testing.T) {
	for _, test := range []struct {
		name       string
		intent     string
		wantLaunch bool
	}{
		{name: "stopped_during_upgrade", intent: "stopped"},
		{name: "enabled_keeps_recovery", intent: "enabled", wantLaunch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(transactionTestHelperEnv, "1")
			root, transaction := transactionTestFixture(t, test.intent)
			driver, err := NewWindowsDriver(root)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := driver.PrepareTrial(ctx, transaction); err != nil {
				t.Fatalf("升级 trial 阶段失败: %v", err)
			}
			if err := driver.Rollback(ctx, transaction); err != nil {
				t.Fatalf("回滚阶段失败: %v", err)
			}

			if launched := transactionTestLaunchAttempted(t, root); launched != test.wantLaunch {
				t.Fatalf("意图 %q 回滚后拉起了隧道 = %v，期望 %v", test.intent, launched, test.wantLaunch)
			}
			if transactionTestManualStartInvoked(t, root) {
				t.Fatal("回滚借用了手动启动入口，会把手动停止的隧道重新打开")
			}
			data, err := os.ReadFile(filepath.Join(root, "named-tunnel-intent.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(data); got != test.intent {
				t.Fatalf("回滚改写了运行意图: %q -> %q", test.intent, got)
			}
			store, err := updateengine.NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			active, err := store.ReadActive()
			if err != nil {
				t.Fatal(err)
			}
			if active.State != updateengine.StateCommitted || active.ActiveVersion != transaction.SourceVersion {
				t.Fatalf("active pointer = %s/%s，期望 committed/%s", active.State, active.ActiveVersion, transaction.SourceVersion)
			}
		})
	}
}
