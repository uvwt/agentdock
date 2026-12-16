package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uvwt/agentdock/internal/installer"
	"github.com/uvwt/agentdock/internal/updateengine"
)

// writeCommittedInstallState 在 root 下落盘一份“已提交安装”的事务，
// 用来验证 --purge 只从状态里读路径。
func writeCommittedInstallState(t *testing.T, root string, transaction installer.Transaction) {
	t.Helper()
	store, err := installer.NewStore(root)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	if transaction.TransactionID == "" {
		transaction.TransactionID = "tx-install-1"
	}
	if transaction.Action == "" {
		transaction.Action = installer.ActionInstall
	}
	if transaction.State == "" {
		transaction.State = updateengine.StateCommitted
	}
	if err := store.WriteTransaction(transaction); err != nil {
		t.Fatalf("write transaction: %v", err)
	}
}

// TestUninstallPurgeRefusesWithoutInstallState 钉住“无状态时拒绝且不猜路径”：
// 没有落盘安装状态时必须报错，且错误里不能出现任何猜出来的删除目录。
func TestUninstallPurgeRefusesWithoutInstallState(t *testing.T) {
	empty := t.TempDir()
	request, handled, err := parseUninstallCommand([]string{"--purge", "--install-root", empty}, io.Discard, io.Discard)
	if handled {
		t.Fatal("--purge 不是帮助请求")
	}
	if err == nil {
		t.Fatalf("没有安装状态时 --purge 必须拒绝，实际返回 request=%+v", request)
	}
	if !strings.Contains(err.Error(), "读不到已落盘的安装状态") {
		t.Fatalf("错误信息没有说明读不到状态：%v", err)
	}
	if !strings.Contains(err.Error(), "--install-root") {
		t.Fatalf("错误信息没有要求显式传参：%v", err)
	}
	for _, guessed := range []string{filepath.Join(empty, "bin"), filepath.Join(empty, "versions")} {
		if strings.Contains(err.Error(), guessed) {
			t.Fatalf("错误信息里出现了猜出来的路径 %s：%v", guessed, err)
		}
	}
	if request.InstallRoot != "" || request.AgentDockHome != "" || request.AgentDockDefaultDir != "" {
		t.Fatalf("拒绝时不能带出任何删除目标，实际 %+v", request)
	}
}

// TestUninstallPurgeReadsTargetsFromCommittedInstall 钉住 --purge 从落盘状态补全四个目录。
func TestUninstallPurgeReadsTargetsFromCommittedInstall(t *testing.T) {
	root := t.TempDir()
	runtimeRoot := filepath.Join(root, "runtime")
	home := filepath.Join(root, "data", ".agentdock")
	defaultDir := filepath.Join(root, "data", "AgentDock")
	writeCommittedInstallState(t, root, installer.Transaction{
		Action:              installer.ActionInstall,
		State:               updateengine.StateCommitted,
		InstallRoot:         root,
		RuntimeRoot:         runtimeRoot,
		AgentDockHome:       home,
		AgentDockDefaultDir: defaultDir,
	})

	request, handled, err := parseUninstallCommand([]string{"--purge", "--install-root", root}, io.Discard, io.Discard)
	if handled || err != nil {
		t.Fatalf("--purge 应成功解析安装状态：handled=%v err=%v", handled, err)
	}
	if request.Action != installer.ActionUninstall {
		t.Fatalf("动作必须是 uninstall，实际 %s", request.Action)
	}
	if !request.PurgeData || !request.PurgeConfig {
		t.Fatalf("--purge 必须等价于 --purge-data（含 purge-config），实际 purge-data=%v purge-config=%v", request.PurgeData, request.PurgeConfig)
	}
	if request.InstallRoot != root || request.RuntimeRoot != runtimeRoot {
		t.Fatalf("安装/运行目录应来自状态：%+v", request)
	}
	if request.AgentDockHome != home || request.AgentDockDefaultDir != defaultDir {
		t.Fatalf("用户数据目录应来自状态：%+v", request)
	}
}

// TestUninstallPurgeKeepsExplicitPaths 钉住显式传入的目录优先，不被状态覆盖。
func TestUninstallPurgeKeepsExplicitPaths(t *testing.T) {
	root := t.TempDir()
	writeCommittedInstallState(t, root, installer.Transaction{
		Action:              installer.ActionInstall,
		State:               updateengine.StateCommitted,
		InstallRoot:         root,
		RuntimeRoot:         filepath.Join(root, "runtime"),
		AgentDockHome:       filepath.Join(root, "data", ".agentdock"),
		AgentDockDefaultDir: filepath.Join(root, "data", "AgentDock"),
	})
	explicitHome := filepath.Join(root, "explicit-home")
	request, _, err := parseUninstallCommand([]string{"--purge", "--install-root", root, "--agentdock-home", explicitHome}, io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("--purge 应成功：%v", err)
	}
	if request.AgentDockHome != explicitHome {
		t.Fatalf("显式 --agentdock-home 应优先，实际 %s", request.AgentDockHome)
	}
}

// TestUninstallPurgeRejectsMismatchedInstallRoot 钉住 --install-root 与状态不一致时明确拒绝。
func TestUninstallPurgeRejectsMismatchedInstallRoot(t *testing.T) {
	root := t.TempDir()
	writeCommittedInstallState(t, root, installer.Transaction{
		Action:              installer.ActionInstall,
		State:               updateengine.StateCommitted,
		InstallRoot:         filepath.Join(root, "somewhere-else"),
		RuntimeRoot:         filepath.Join(root, "runtime"),
		AgentDockHome:       filepath.Join(root, "data", ".agentdock"),
		AgentDockDefaultDir: filepath.Join(root, "data", "AgentDock"),
	})
	_, _, err := parseUninstallCommand([]string{"--purge", "--install-root", root}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("--install-root 与安装状态记录不一致时必须报错")
	}
	if !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("错误信息没有说明不一致：%v", err)
	}
}

// TestUninstallLegacyFlagsStillParseAsBefore 钉住 install.sh / OS 适配层用的老参数没有被解析行为改动。
func TestUninstallLegacyFlagsStillParseAsBefore(t *testing.T) {
	request, handled, err := parseUninstallCommand([]string{
		"--install-root", "/tmp/agentdock-install",
		"--runtime-root", "/tmp/agentdock-runtime",
		"--purge-data",
		"--agentdock-home", "/tmp/agentdock-home",
		"--agentdock-default-dir", "/tmp/agentdock-default",
		"--service-name", "agentdock",
		"--service-manager", "auto",
		"--systemd-dir", "/tmp/systemd",
		"--openrc-dir", "/tmp/openrc",
		"--launch-agents-dir", "/tmp/agents",
		"--task-name", "AgentDock",
		"--defer-commit",
	}, io.Discard, io.Discard)
	if handled || err != nil {
		t.Fatalf("老参数组合必须继续可解析：handled=%v err=%v", handled, err)
	}
	if request.InstallRoot != "/tmp/agentdock-install" || request.RuntimeRoot != "/tmp/agentdock-runtime" {
		t.Fatalf("目录参数解析结果不对：%+v", request)
	}
	if !request.PurgeData || !request.PurgeConfig || !request.DeferCommit {
		t.Fatalf("purge/defer 意图解析结果不对：%+v", request)
	}
	if request.SystemdDir != "/tmp/systemd" || request.OpenRCDir != "/tmp/openrc" || request.LaunchAgentsDir != "/tmp/agents" || request.TaskName != "AgentDock" {
		t.Fatalf("内部参数解析结果不对：%+v", request)
	}
	if request.AgentDockHome != "/tmp/agentdock-home" || request.AgentDockDefaultDir != "/tmp/agentdock-default" {
		t.Fatalf("用户数据目录解析结果不对：%+v", request)
	}
}
