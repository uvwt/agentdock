//go:build windows

package desktopruntime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/uvwt/agentdock/internal/updateengine"
)

// 这组用例覆盖「停止和启动抢跑」的窗口：supervisor 进程已经创建，但还没拿到单实例 mutex
// 和停止事件。必须保证 stop 先落下停止信号并等这个进程看到信号退出，迟到的进程不能拉起
// cloudflared，也不能在停止成功后留下任何 supervisor。

func TestTunnelSupervisorHandshakeHelperProcess(t *testing.T) {
	if os.Getenv("AGENTDOCK_TEST_TUNNEL_HANDSHAKE_HELPER") != "1" {
		t.Skip("helper process only")
	}
	root := os.Getenv("AGENTDOCK_TEST_TUNNEL_RUNTIME_ROOT")
	readyPath := os.Getenv("AGENTDOCK_TEST_TUNNEL_READY_PATH")
	releasePath := os.Getenv("AGENTDOCK_TEST_TUNNEL_RELEASE_PATH")
	resultPath := os.Getenv("AGENTDOCK_TEST_TUNNEL_RESULT_PATH")
	if root == "" || resultPath == "" {
		t.Fatal("helper environment is incomplete")
	}
	writeResult := func(value string) {
		if err := os.WriteFile(resultPath, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 模拟「进程已经创建，还没来得及初始化」：停在入口处等测试放行。
	if readyPath != "" {
		if err := os.WriteFile(readyPath, []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if releasePath != "" {
		deadline := time.Now().Add(30 * time.Second)
		for {
			if _, err := os.Stat(releasePath); err == nil {
				break
			}
			if time.Now().After(deadline) {
				writeResult("release-timeout")
				t.Fatal("handshake helper was never released")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	guard, stale, err := enterTunnelSupervisor(root)
	if err != nil {
		writeResult("error")
		t.Fatal(err)
	}
	if stale {
		// 停止请求在初始化之前到达：直接退出，不进入运行态。
		writeResult("stale")
		return
	}
	if guard == nil {
		writeResult("duplicate")
		return
	}
	defer guard.Close()
	writeResult("running")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		stopped, err := guard.stopRequested()
		if err != nil {
			writeResult("error")
			t.Fatal(err)
		}
		if stopped {
			writeResult("stopped")
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	writeResult("run-timeout")
}

func handshakeTestRuntime(t *testing.T) (string, Manifest, updateengine.WindowsLayout) {
	t.Helper()
	root, manifest, layout := recoveryTestLayout(t)
	copyTunnelSupervisorTestBinary(t, layout.GenerationCore("v0.9.1"))
	return root, manifest, layout
}

func startTunnelHandshakeHelper(t *testing.T, binary, root, ready, release, result string) *exec.Cmd {
	t.Helper()
	command := exec.Command(binary, "-test.run=^TestTunnelSupervisorHandshakeHelperProcess$")
	command.Env = append(os.Environ(),
		"AGENTDOCK_TEST_TUNNEL_HANDSHAKE_HELPER=1",
		"AGENTDOCK_TEST_TUNNEL_RUNTIME_ROOT="+root,
		"AGENTDOCK_TEST_TUNNEL_READY_PATH="+ready,
		"AGENTDOCK_TEST_TUNNEL_RELEASE_PATH="+release,
		"AGENTDOCK_TEST_TUNNEL_RESULT_PATH="+result,
	)
	logFile, err := os.Create(result + ".log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	command.Stdout = logFile
	command.Stderr = logFile
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_, _ = command.Process.Wait()
		}
	})
	return command
}

func waitForTestFileContent(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(data)) != "" {
			return strings.TrimSpace(string(data))
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 超时: %v", filepath.Base(path), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTunnelSupervisorStopDuringLaunchWindow 覆盖：进程刚创建、stop event / mutex 都还没建立时
// 收到 stop。修复前 stop 会把这当成「没有 supervisor 在跑」直接报成功，随后迟到的 supervisor
// 又会正常启动 cloudflared。
func TestTunnelSupervisorStopDuringLaunchWindow(t *testing.T) {
	root, manifest, layout := handshakeTestRuntime(t)
	runtime := tunnelRuntime{root: root, manifest: manifest}

	// 启动方拉起 supervisor 前会清掉上一轮遗留的停止信号，这是这一代 supervisor 的启动凭据。
	if err := resetTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(root, "helper-ready")
	release := filepath.Join(root, "helper-release")
	result := filepath.Join(root, "helper-result")
	helper := startTunnelHandshakeHelper(t, layout.GenerationCore("v0.9.1"), root, ready, release, result)
	waitForTestFileContent(t, ready, 10*time.Second)

	// 进程已经创建，但还没建 mutex / stop event；stop 恰好在这个窗口到达。
	if err := recordTunnelSupervisorLaunch(root, helper.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}

	// 放行 helper：它初始化时只能看到停止信号并直接退出，不能进入运行态。
	if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := waitTunnelSupervisorLaunchExit(context.Background(), runtime, 10*time.Second); err != nil {
		helperLog, _ := os.ReadFile(result + ".log")
		helperResult, _ := os.ReadFile(result)
		t.Fatalf("stop 没等到迟到的 supervisor 退出: %v；helper 结果=%q 输出=%s", err, strings.TrimSpace(string(helperResult)), helperLog)
	}
	if err := helper.Wait(); err != nil {
		t.Fatalf("helper 退出失败: %v", err)
	}
	if got := waitForTestFileContent(t, result, time.Second); got != "stale" {
		t.Fatalf("迟到的 supervisor 结果 = %q，期望 stale：停止请求在初始化前到达时不能启动", got)
	}
	if owner, err := activeTunnelSupervisorPIDForRuntime(root, manifest); err != nil || owner != 0 {
		t.Fatalf("停止后仍有 supervisor: owner=%d err=%v", owner, err)
	}
	if _, err := os.Stat(filepath.Join(root, tunnelSupervisorLaunchPIDFile)); !os.IsNotExist(err) {
		t.Fatalf("停止后启动记录应该被清掉: %v", err)
	}
}

// TestTunnelSupervisorDuplicateLaunchKeepsSingleInstance 覆盖：重复启动只有第一个实例进入运行态，
// 第二个安静退出；停止时第一个实例仍然能被停止事件唤醒。
func TestTunnelSupervisorDuplicateLaunchKeepsSingleInstance(t *testing.T) {
	root, manifest, layout := handshakeTestRuntime(t)
	if err := resetTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	firstResult := filepath.Join(root, "first-result")
	first := startTunnelHandshakeHelper(t, layout.GenerationCore("v0.9.1"), root, "", "", firstResult)
	if got := waitForTestFileContent(t, firstResult, 10*time.Second); got != "running" {
		t.Fatalf("第一个 supervisor 结果 = %q，期望 running", got)
	}

	secondResult := filepath.Join(root, "second-result")
	second := startTunnelHandshakeHelper(t, layout.GenerationCore("v0.9.1"), root, "", "", secondResult)
	if err := second.Wait(); err != nil {
		t.Fatalf("重复启动的 supervisor 应该安静退出: %v", err)
	}
	if got := waitForTestFileContent(t, secondResult, time.Second); got != "duplicate" {
		t.Fatalf("重复启动的 supervisor 结果 = %q，期望 duplicate", got)
	}
	if owner, err := activeTunnelSupervisorPIDForRuntime(root, manifest); err != nil || owner != uint32(first.Process.Pid) {
		t.Fatalf("单实例归属错误: owner=%d want=%d err=%v", owner, first.Process.Pid, err)
	}
	if err := os.WriteFile(filepath.Join(root, "second-never-led"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	if err := waitTunnelSupervisorStopped(context.Background(), root, 10*time.Second); err != nil {
		t.Fatalf("停止第一个 supervisor 失败: %v", err)
	}
	if err := first.Wait(); err != nil {
		t.Fatalf("第一个 supervisor 退出失败: %v", err)
	}
	if got := waitForTestFileContent(t, firstResult, time.Second); got != "stopped" {
		t.Fatalf("第一个 supervisor 最终结果 = %q，期望 stopped", got)
	}
}

// TestTunnelSupervisorStopWaitsForPendingLaunch 覆盖：stop 对「还在启动窗口里的进程」的有界等待，
// 以及已经退出 / 不属于当前安装的进程不会把 stop 卡住。
func TestTunnelSupervisorStopWaitsForPendingLaunch(t *testing.T) {
	root, manifest, layout := handshakeTestRuntime(t)
	runtime := tunnelRuntime{root: root, manifest: manifest}
	ready := filepath.Join(root, "pending-ready")
	release := filepath.Join(root, "pending-release")
	result := filepath.Join(root, "pending-result")
	helper := startTunnelHandshakeHelper(t, layout.GenerationCore("v0.9.1"), root, ready, release, result)
	waitForTestFileContent(t, ready, 10*time.Second)

	if err := recordTunnelSupervisorLaunch(root, helper.Process.Pid); err != nil {
		t.Fatal(err)
	}
	// 进程还停在启动窗口里没退出：等待必须有界，不能把「还没退出」当成已停止。
	if err := waitTunnelSupervisorLaunchExit(context.Background(), runtime, 200*time.Millisecond); err == nil {
		t.Fatal("还没退出的 supervisor 启动进程被当成已退出")
	}

	// 不属于当前安装的进程不能成为阻塞源。
	if err := recordTunnelSupervisorLaunch(root, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if err := waitTunnelSupervisorLaunchExit(context.Background(), runtime, 200*time.Millisecond); err != nil {
		t.Fatalf("无关进程阻塞了 stop: %v", err)
	}

	// 放行后它进入运行态，随后 stop 要能正常送达并等到进程退出。
	if err := recordTunnelSupervisorLaunch(root, helper.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := waitForTestFileContent(t, result, 10*time.Second); got != "running" {
		t.Fatalf("放行后的 supervisor 结果 = %q，期望 running", got)
	}
	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	if err := waitTunnelSupervisorStopped(context.Background(), root, 10*time.Second); err != nil {
		t.Fatalf("停止 supervisor 失败: %v", err)
	}
	if err := waitTunnelSupervisorLaunchExit(context.Background(), runtime, 10*time.Second); err != nil {
		t.Fatalf("等待启动进程退出失败: %v", err)
	}
	if err := helper.Wait(); err != nil {
		t.Fatalf("helper 退出失败: %v", err)
	}

	// 已经退出的进程记录不能让后续 stop 卡住。
	if err := recordTunnelSupervisorLaunch(root, helper.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := waitTunnelSupervisorLaunchExit(context.Background(), runtime, time.Second); err != nil {
		t.Fatalf("已经退出的启动记录不应让 stop 卡住: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, tunnelSupervisorLaunchPIDFile)); !os.IsNotExist(err) {
		t.Fatalf("等完后启动记录应该被清掉: %v", err)
	}
}

// TestTunnelSupervisorStopMarkerClearableByNextLaunch 覆盖：停止请求必须比 stop 进程活得久，
// 迟到的 supervisor 在 stop 结束后启动仍然要退出；而用户随后再次启动时，启动方清掉标记后
// 新 supervisor 能正常进入运行态。
func TestTunnelSupervisorStopMarkerClearableByNextLaunch(t *testing.T) {
	root, _, layout := handshakeTestRuntime(t)
	if err := resetTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	// 模拟上一次 stop 已经结束：它的进程退出后停止事件随之销毁，只剩下持久标记。
	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	if requested, err := tunnelSupervisorStopRequested(root); err != nil || !requested {
		t.Fatalf("停止请求没有持久化: requested=%v err=%v", requested, err)
	}

	lateResult := filepath.Join(root, "late-result")
	late := startTunnelHandshakeHelper(t, layout.GenerationCore("v0.9.1"), root, "", "", lateResult)
	if err := late.Wait(); err != nil {
		t.Fatalf("迟到的 supervisor 退出失败: %v", err)
	}
	if got := waitForTestFileContent(t, lateResult, time.Second); got != "stale" {
		t.Fatalf("停止之后才启动的 supervisor 结果 = %q，期望 stale", got)
	}

	// 用户再次启动：启动方清掉停止标记并重置事件，新一代 supervisor 正常进入运行态。
	if err := resetTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	if err := clearTunnelSupervisorStopMarker(root); err != nil {
		t.Fatal(err)
	}
	runningResult := filepath.Join(root, "running-result")
	helper := startTunnelHandshakeHelper(t, layout.GenerationCore("v0.9.1"), root, "", "", runningResult)
	if got := waitForTestFileContent(t, runningResult, 10*time.Second); got != "running" {
		t.Fatalf("再次启动后的 supervisor 结果 = %q，期望 running", got)
	}
	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	if err := waitTunnelSupervisorStopped(context.Background(), root, 10*time.Second); err != nil {
		t.Fatalf("停止再次启动的 supervisor 失败: %v", err)
	}
	if err := helper.Wait(); err != nil {
		t.Fatalf("supervisor 退出失败: %v", err)
	}
	if got := waitForTestFileContent(t, runningResult, time.Second); got != "stopped" {
		t.Fatalf("supervisor 最终结果 = %q，期望 stopped", got)
	}
}
