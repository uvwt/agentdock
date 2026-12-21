//go:build windows

package desktopruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"testing"
	"time"
)

// quick supervisor 在 cloudflared 活着时阻塞在 Wait 上，没有 named 模式的监控循环。
// 停止请求必须能让这一轮尽快结束，否则 stopTunnel 等「启动进程退出」会一直等到
// 10s 超时（CI Windows 安装器用例里的 Tunnel supervisor 启动进程未在 10s 内退出）。
func TestQuickTunnelRoundEndsWhenStopRequested(t *testing.T) {
	root := t.TempDir()
	guard, err := acquireTunnelSupervisor(root)
	if err != nil {
		t.Fatal(err)
	}
	if guard == nil {
		t.Fatal("期待拿到单实例 guard")
	}
	defer guard.Close()

	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runQuickTunnelRound(t.Context(), guard.stopRequested, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-started
	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("停止请求应取消本轮上下文，得到 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("停止请求发出后 quick 轮次 3s 内没有结束")
	}
}

// 没有停止请求时观察者不能打断正常的一轮，轮次结束后也不能留下阻塞的观察协程。
func TestQuickTunnelRoundKeepsRunContextAliveWithoutStop(t *testing.T) {
	root := t.TempDir()
	guard, err := acquireTunnelSupervisor(root)
	if err != nil {
		t.Fatal(err)
	}
	if guard == nil {
		t.Fatal("期待拿到单实例 guard")
	}
	defer guard.Close()

	finished := make(chan error, 1)
	go func() {
		finished <- runQuickTunnelRound(t.Context(), guard.stopRequested, func(ctx context.Context) error {
			time.Sleep(600 * time.Millisecond)
			return ctx.Err()
		})
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("没有停止请求时不应取消本轮: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("quick 轮次没有在预期时间内返回")
	}
}

// TestQuickTunnelSleepingCloudflaredHelper 是 quick supervisor 底下那个「一直活着的
// cloudflared」：写好自己的 PID 后长睡，直到被随本轮上下文取消而杀掉。
func TestQuickTunnelSleepingCloudflaredHelper(t *testing.T) {
	if os.Getenv("AGENTDOCK_TEST_SLEEPING_CLOUDFLARED") != "1" {
		t.Skip("helper process only")
	}
	if pidPath := os.Getenv("AGENTDOCK_TEST_SLEEPING_CLOUDFLARED_PID"); pidPath != "" {
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Minute)
}

// TestQuickTunnelStopHelperProcess 用真实代码路径扮演 quick 模式的 supervisor：
// 拿到单实例 guard 后走 runQuickTunnelRound，底下的 cloudflared 是一个独立子进程。
func TestQuickTunnelStopHelperProcess(t *testing.T) {
	if os.Getenv("AGENTDOCK_TEST_QUICK_SUPERVISOR_HELPER") != "1" {
		t.Skip("helper process only")
	}
	root := os.Getenv("AGENTDOCK_TEST_QUICK_SUPERVISOR_ROOT")
	readyPath := os.Getenv("AGENTDOCK_TEST_QUICK_SUPERVISOR_READY")
	childPidPath := os.Getenv("AGENTDOCK_TEST_QUICK_SUPERVISOR_CHILD_PID")
	if root == "" || readyPath == "" || childPidPath == "" {
		t.Fatal("helper environment is incomplete")
	}
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	guard, stale, err := enterTunnelSupervisor(root)
	if err != nil {
		t.Fatal(err)
	}
	if stale || guard == nil {
		t.Fatal("期待拿到单实例 guard")
	}
	defer guard.Close()

	_ = runQuickTunnelRound(context.Background(), guard.stopRequested, func(ctx context.Context) error {
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQuickTunnelSleepingCloudflaredHelper$")
		command.Env = append(os.Environ(),
			"AGENTDOCK_TEST_SLEEPING_CLOUDFLARED=1",
			"AGENTDOCK_TEST_SLEEPING_CLOUDFLARED_PID="+childPidPath,
		)
		if err := command.Start(); err != nil {
			return err
		}
		if err := os.WriteFile(readyPath, []byte("ready"), 0o600); err != nil {
			_ = command.Process.Kill()
			return err
		}
		return command.Wait()
	})
}

// TestStopTunnelCompletesWhenQuickSupervisorSeesStop 复刻 CI Windows 安装器用例的
// `tunnel regenerate` 第一步：quick supervisor 正在监督 cloudflared 时必须能收到停止
// 信号并退出。修复前这条路径会卡满 tunnelSupervisorStopTimeout 并报
// 「Tunnel supervisor 启动进程 <pid> 未在 10s 内退出」。
func TestStopTunnelCompletesWhenQuickSupervisorSeesStop(t *testing.T) {
	isolateWindowsRunKey(t)
	root := t.TempDir()
	helperBinary := filepath.Join(root, "bin", "agentdock-core.exe")
	copyTunnelSupervisorTestBinary(t, helperBinary)
	port := 28903
	manifest := Manifest{
		SchemaVersion:   SchemaVersion,
		AgentDockBinary: helperBinary,
		TrayBinary:      filepath.Join(root, "bin", "agentdock-tray.exe"),
		Host:            "127.0.0.1",
		Port:            port,
		LocalMCPURL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
		TunnelMode:      "quick",
		PublicURL:       "https://first-agentdock-test.trycloudflare.com",
	}
	if err := Save(filepath.Join(root, "runtime.json"), manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cloudflared-mode.txt"), []byte("quick\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeText(filepath.Join(root, "quick-tunnel-url.txt"), "https://first-agentdock-test.trycloudflare.com"); err != nil {
		t.Fatal(err)
	}
	runtime, err := loadTunnelRuntime(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}

	readyPath := filepath.Join(root, "quick-supervisor-ready.txt")
	childPidPath := filepath.Join(root, "sleeping-cloudflared.pid")
	command := exec.Command(helperBinary, "-test.run=^TestQuickTunnelStopHelperProcess$")
	command.Env = append(os.Environ(),
		"AGENTDOCK_TEST_QUICK_SUPERVISOR_HELPER=1",
		"AGENTDOCK_TEST_QUICK_SUPERVISOR_ROOT="+root,
		"AGENTDOCK_TEST_QUICK_SUPERVISOR_READY="+readyPath,
		"AGENTDOCK_TEST_QUICK_SUPERVISOR_CHILD_PID="+childPidPath,
	)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if data, err := os.ReadFile(childPidPath); err == nil {
			if pid, err := strconv.Atoi(string(data)); err == nil {
				if process, err := os.FindProcess(pid); err == nil {
					_ = process.Kill()
				}
			}
		}
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_, _ = command.Process.Wait()
		}
	})
	waitForTestFileContent(t, readyPath, 15*time.Second)
	waitForTestFileContent(t, childPidPath, 15*time.Second)
	if err := recordTunnelSupervisorLaunch(root, command.Process.Pid); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	if err := stopTunnel(t.Context(), runtime); err != nil {
		t.Fatalf("stopTunnel 失败: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= tunnelSupervisorStopTimeout {
		t.Fatalf("stopTunnel 用了 %s，超过启动进程退出等待上限", elapsed)
	}
	for _, name := range []string{tunnelSupervisorLaunchPIDFile, tunnelSupervisorPIDFile} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("停止后仍残留 %s", name)
		}
	}
}
