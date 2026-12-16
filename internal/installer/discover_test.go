package installer

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/uvwt/agentdock/internal/envstore"
	"github.com/uvwt/agentdock/internal/updateengine"
)

func writeTestTransaction(t *testing.T, root string, transaction Transaction) {
	t.Helper()
	store, err := NewStore(root)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	if err := store.WriteTransaction(transaction); err != nil {
		t.Fatalf("write transaction: %v", err)
	}
}

// TestUninstallStateCandidatesCoversExecutableLayouts 钉住两种安装布局都能被候选覆盖。
func TestUninstallStateCandidatesCoversExecutableLayouts(t *testing.T) {
	// 用 t.TempDir + filepath.Join 构造，避免依赖 POSIX 路径字面量。
	root := filepath.Join(t.TempDir(), "agentdock")
	binDir := filepath.Join(root, "bin")
	candidates := UninstallStateCandidates(filepath.Join(binDir, "agentdock"))
	if len(candidates) == 0 {
		t.Fatal("候选目录不能为空")
	}
	if candidates[0] != binDir {
		t.Fatalf("第一候选应先是可执行文件所在目录 %s，实际 %s", binDir, candidates[0])
	}
	found := false
	for _, candidate := range candidates {
		if candidate == root {
			found = true
		}
	}
	if !found {
		t.Fatalf("候选目录必须包含安装根目录 %s，实际 %v", root, candidates)
	}
}

// TestDiscoverUninstallStateRootRejectsMissingAndAmbiguous 钉住“读不到/多份”都报错，不猜。
func TestDiscoverUninstallStateRootRejectsMissingAndAmbiguous(t *testing.T) {
	empty := t.TempDir()
	if _, err := DiscoverUninstallStateRoot([]string{empty, filepath.Join(empty, "nope")}); err == nil {
		t.Fatal("没有安装状态时必须报错")
	} else if !strings.Contains(err.Error(), "找不到可卸载的安装状态") {
		t.Fatalf("错误信息应说明找不到状态：%v", err)
	}

	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	if err := os.MkdirAll(filepath.Join(first, "install"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeTestTransaction(t, first, Transaction{Action: ActionInstall, State: updateengine.StateCommitted, InstallRoot: first, RuntimeRoot: first})
	second = filepath.Dir(first)
	writeTestTransaction(t, second, Transaction{Action: ActionInstall, State: updateengine.StateCommitted, InstallRoot: second, RuntimeRoot: second})

	if _, err := DiscoverUninstallStateRoot([]string{first, second}); err == nil {
		t.Fatal("多份安装状态有歧义时必须报错")
	} else if !strings.Contains(err.Error(), "发现多个安装状态") {
		t.Fatalf("错误信息应说明歧义：%v", err)
	}
}

// TestDiscoverUninstallStateRootFindsSingleState 钉住唯一命中会返回该目录。
func TestDiscoverUninstallStateRootFindsSingleState(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agentdock")
	writeTestTransaction(t, root, Transaction{Action: ActionInstall, State: updateengine.StateCommitted, InstallRoot: root, RuntimeRoot: root})
	stateRoot, err := DiscoverUninstallStateRoot([]string{filepath.Join(root, "bin"), root})
	if err != nil {
		t.Fatalf("唯一状态应命中：%v", err)
	}
	if stateRoot != root {
		t.Fatalf("应返回命中的安装根目录 %s，实际 %s", root, stateRoot)
	}
}

// TestResolveUninstallTargetsRequiresCommittedInstall 钉住 trial / uninstall 事务都不算可卸载安装。
func TestResolveUninstallTargetsRequiresCommittedInstall(t *testing.T) {
	trialRoot := filepath.Join(t.TempDir(), "trial")
	writeTestTransaction(t, trialRoot, Transaction{Action: ActionInstall, State: updateengine.StateTrial, InstallRoot: trialRoot, RuntimeRoot: trialRoot})
	if _, err := ResolveUninstallTargets(trialRoot); err == nil {
		t.Fatal("trial 状态的安装不能被当成可卸载安装")
	} else if !strings.Contains(err.Error(), "不是 committed") {
		t.Fatalf("错误信息应说明状态不是 committed：%v", err)
	}

	uninstalledRoot := filepath.Join(t.TempDir(), "uninstalled")
	writeTestTransaction(t, uninstalledRoot, Transaction{Action: ActionUninstall, State: updateengine.StateCommitted, InstallRoot: uninstalledRoot, RuntimeRoot: uninstalledRoot})
	if _, err := ResolveUninstallTargets(uninstalledRoot); err == nil {
		t.Fatal("已经卸载过的事务不能再当安装状态")
	} else if !strings.Contains(err.Error(), "没有可卸载的安装状态") {
		t.Fatalf("错误信息应说明没有可卸载安装：%v", err)
	}
}

// TestResolveUninstallTargetsReadsTargetsAndEnvFallback 钉住事务字段优先，缺失时回落到 agentdock.env。
func TestResolveUninstallTargetsReadsTargetsAndEnvFallback(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agentdock")
	runtimeRoot := filepath.Join(root, "runtime")
	writeTestTransaction(t, root, Transaction{
		TransactionID: "tx-1",
		Action:        ActionInstall,
		State:         updateengine.StateCommitted,
		InstallRoot:   root,
		RuntimeRoot:   runtimeRoot,
	})
	if err := os.MkdirAll(runtimeRoot, 0o755); err != nil {
		t.Fatalf("mkdir runtime: %v", err)
	}
	home := filepath.Join(root, "data", ".agentdock")
	work := filepath.Join(root, "data", "AgentDock")
	// 必须按生产写入方的编码落盘：Windows 路径含反斜杠，裸拼会被解析器当转义吃掉。
	env := marshalInstallEnv(map[string]string{
		"AGENTDOCK_HOME":        home,
		"AGENTDOCK_DEFAULT_DIR": work,
	})
	if err := os.WriteFile(filepath.Join(runtimeRoot, "agentdock.env"), env, 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	targets, err := ResolveUninstallTargets(root)
	if err != nil {
		t.Fatalf("应从 agentdock.env 补出用户数据目录：%v", err)
	}
	if targets.InstallRoot != root || targets.RuntimeRoot != runtimeRoot {
		t.Fatalf("安装/运行目录应来自事务：%+v", targets)
	}
	if targets.AgentDockHome != home || targets.AgentDockDefaultDir != work {
		t.Fatalf("用户数据目录应来自 agentdock.env：%+v", targets)
	}
}

// TestResolveUninstallTargetsRejectsMissingUserDataDirs 钉住状态里没有用户数据目录时报错并要求显式传参。
func TestResolveUninstallTargetsRejectsMissingUserDataDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agentdock")
	writeTestTransaction(t, root, Transaction{
		Action:      ActionInstall,
		State:       updateengine.StateCommitted,
		InstallRoot: root,
		RuntimeRoot: root,
	})
	_, err := ResolveUninstallTargets(root)
	if err == nil {
		t.Fatal("缺少用户数据目录时必须报错")
	}
	if !strings.Contains(err.Error(), "--agentdock-home") || !strings.Contains(err.Error(), "--agentdock-default-dir") {
		t.Fatalf("错误信息应要求显式传两个目录参数：%v", err)
	}
}

// TestResolveUninstallTargetsRejectsMissingState 钉住完全没有状态文件时明确报错。
func TestResolveUninstallTargetsRejectsMissingState(t *testing.T) {
	root := t.TempDir()
	_, err := ResolveUninstallTargets(root)
	if err == nil {
		t.Fatal("没有 transaction.json 时必须报错")
	}
	if !strings.Contains(err.Error(), "读不到已落盘的安装状态") {
		t.Fatalf("错误信息应说明读不到状态：%v", err)
	}
	if runtime.GOOS == "windows" && !strings.Contains(err.Error(), root) {
		t.Fatalf("错误信息应带上尝试过的路径：%v", err)
	}
}

// TestInstallEnvRoundTripKeepsWindowsPath 钉住 agentdock.env 的写读往返对反斜杠路径无损：
// Windows 路径含 `\`，写入方用 marshalInstallEnv 转义，解析方按同一规则还原。
// 这个用例不依赖宿主路径形态，在 Linux/macOS 上也能守住 Windows 那条回归。
func TestInstallEnvRoundTripKeepsWindowsPath(t *testing.T) {
	values := map[string]string{
		"AGENTDOCK_HOME":        `C:\Users\runneradmin\AppData\Local\AgentDock\home`,
		"AGENTDOCK_DEFAULT_DIR": `C:\Users\runner admin\Documents\AgentDock`,
	}
	path := filepath.Join(t.TempDir(), "agentdock.env")
	if err := os.WriteFile(path, marshalInstallEnv(values), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	parsed, err := envstore.ParseFile(path)
	if err != nil {
		t.Fatalf("parse env: %v", err)
	}
	for key, want := range values {
		if parsed[key] != want {
			t.Fatalf("%s 写读往返丢失字符：want %q got %q", key, want, parsed[key])
		}
	}
}
