//go:build windows

package desktopruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const (
	tunnelSupervisorPIDFile = "tunnel-supervisor.pid"
	// 启动记录只由拉起 supervisor 的进程写入，标识「这个进程还没初始化完」的窗口。
	tunnelSupervisorLaunchPIDFile = "tunnel-supervisor-launch.pid"
	// 停止请求标记。内核事件在最后一个句柄关闭时就被销毁：如果 stop 和 supervisor 不在
	// 同一个进程里，stop 进程退出后事件就没了，迟到的 supervisor 会创建出一个全新的
	// 未置位事件并把云隧道拉起来。落成文件才能让停止请求跨进程生命周期一直有效。
	tunnelSupervisorStopMarkerFile = "tunnel-supervisor-stop.request"
)

// tunnelSupervisorGuard 持有 supervisor 的单实例 mutex 和停止信号。
// stopEvent 同时是「停止请求已发出」的唯一凭据：启动方在拉起 supervisor 之前清掉它，
// stop 会把它建出来并置位，supervisor 拿到 mutex 后第一件事就是检查它。
type tunnelSupervisorGuard struct {
	mutex      windows.Handle
	stopEvent  windows.Handle
	pidPath    string
	launchPath string
}

func acquireTunnelSupervisor(runtimeRoot string) (*tunnelSupervisorGuard, error) {
	mutexName, err := windows.UTF16PtrFromString(tunnelSupervisorObjectName("mutex", runtimeRoot))
	if err != nil {
		return nil, err
	}
	mutex, createErr := windows.CreateMutex(nil, true, mutexName)
	if mutex == 0 {
		return nil, fmt.Errorf("创建 Tunnel supervisor mutex 失败: %w", createErr)
	}
	if errors.Is(createErr, windows.ERROR_ALREADY_EXISTS) {
		result, waitErr := windows.WaitForSingleObject(mutex, 0)
		if waitErr != nil {
			_ = windows.CloseHandle(mutex)
			return nil, fmt.Errorf("检查 Tunnel supervisor mutex 失败: %w", waitErr)
		}
		if result == uint32(windows.WAIT_TIMEOUT) {
			_ = windows.CloseHandle(mutex)
			return nil, nil
		}
		if result != uint32(windows.WAIT_OBJECT_0) && result != uint32(windows.WAIT_ABANDONED) {
			_ = windows.CloseHandle(mutex)
			return nil, fmt.Errorf("检查 Tunnel supervisor mutex 返回未知状态: 0x%x", result)
		}
	}

	stopEventName, err := windows.UTF16PtrFromString(tunnelSupervisorObjectName("stop", runtimeRoot))
	if err != nil {
		_ = windows.ReleaseMutex(mutex)
		_ = windows.CloseHandle(mutex)
		return nil, err
	}
	stopEvent, eventErr := windows.CreateEvent(nil, 1, 0, stopEventName)
	if stopEvent == 0 {
		_ = windows.ReleaseMutex(mutex)
		_ = windows.CloseHandle(mutex)
		return nil, fmt.Errorf("创建 Tunnel supervisor stop event 失败: %w", eventErr)
	}
	// 这里不能清掉停止信号：stop 可能抢在这个进程初始化完成前到达，信号已经置位，
	// 新一代 supervisor 必须看到它并退出，而不是把停止请求抹掉后继续拉起 cloudflared。

	pidPath := filepath.Join(runtimeRoot, tunnelSupervisorPIDFile)
	if err := writeRuntimeText(pidPath, strconv.Itoa(os.Getpid())); err != nil {
		_ = windows.CloseHandle(stopEvent)
		_ = windows.ReleaseMutex(mutex)
		_ = windows.CloseHandle(mutex)
		return nil, err
	}
	return &tunnelSupervisorGuard{
		mutex:      mutex,
		stopEvent:  stopEvent,
		pidPath:    pidPath,
		launchPath: filepath.Join(runtimeRoot, tunnelSupervisorLaunchPIDFile),
	}, nil
}

// enterTunnelSupervisor 是 supervisor 进程启动时的握手：拿到单实例 guard 后立刻确认
// 这一轮启动有没有被 stop 抢先，避免在「进程已创建、mutex/stop event 还没建好」的窗口里
// 既挡不住停止，又在停止之后迟到拉起 cloudflared。
// 停止请求有两个来源：仍然存活的停止事件，以及 stop 留下的持久标记（stop 进程可能早已
// 退出，它的事件句柄一关事件就销毁了，但标记还在）。
// 返回 guard==nil 表示已有别的 supervisor 在运行；stale=true 表示停止请求已经先到。
func enterTunnelSupervisor(runtimeRoot string) (*tunnelSupervisorGuard, bool, error) {
	guard, err := acquireTunnelSupervisor(runtimeRoot)
	if err != nil || guard == nil {
		return guard, false, err
	}
	stopped, err := guard.stopRequested()
	if err == nil && !stopped {
		stopped, err = tunnelSupervisorStopRequested(runtimeRoot)
	}
	if err != nil {
		guard.Close()
		return nil, false, err
	}
	if stopped {
		guard.Close()
		return nil, true, nil
	}
	return guard, false, nil
}

func (guard *tunnelSupervisorGuard) Close() {
	if guard == nil {
		return
	}
	_ = os.Remove(guard.pidPath)
	clearTunnelSupervisorLaunch(guard.launchPath, os.Getpid())
	if guard.stopEvent != 0 {
		_ = windows.CloseHandle(guard.stopEvent)
	}
	if guard.mutex != 0 {
		_ = windows.ReleaseMutex(guard.mutex)
		_ = windows.CloseHandle(guard.mutex)
	}
}

func (guard *tunnelSupervisorGuard) stopRequested() (bool, error) {
	result, err := windows.WaitForSingleObject(guard.stopEvent, 0)
	if err != nil {
		return false, err
	}
	switch result {
	case uint32(windows.WAIT_OBJECT_0):
		return true, nil
	case uint32(windows.WAIT_TIMEOUT):
		return false, nil
	default:
		return false, fmt.Errorf("等待 Tunnel supervisor stop event 返回未知状态: 0x%x", result)
	}
}

func (guard *tunnelSupervisorGuard) waitRetry(ctx context.Context, delay time.Duration) (bool, error) {
	deadline := time.Now().Add(delay)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		wait := remaining
		if wait > 500*time.Millisecond {
			wait = 500 * time.Millisecond
		}
		result, err := windows.WaitForSingleObject(guard.stopEvent, uint32(wait.Milliseconds()))
		if err != nil {
			return false, err
		}
		switch result {
		case uint32(windows.WAIT_OBJECT_0):
			return true, nil
		case uint32(windows.WAIT_TIMEOUT):
		default:
			return false, fmt.Errorf("等待 Tunnel supervisor 重试返回未知状态: 0x%x", result)
		}
	}
}

// 停止信号必须在 supervisor 进程可能还没建好事件时就落下：OpenEvent 找不到事件时
// 直接返回成功，等于把停止请求丢掉，后面初始化完的 supervisor 会照常拉起 cloudflared。
func signalTunnelSupervisorStop(runtimeRoot string) error {
	// 先落下持久标记再置位事件：即使此刻没有存活的 supervisor（事件随后就被销毁），
	// 迟到启动的 supervisor 初始化时也能看到停止请求并直接退出。
	if err := markTunnelSupervisorStop(runtimeRoot); err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(tunnelSupervisorObjectName("stop", runtimeRoot))
	if err != nil {
		return err
	}
	event, createErr := windows.CreateEvent(nil, 1, 0, name)
	if event == 0 {
		return fmt.Errorf("创建 Tunnel supervisor stop event 失败: %w", createErr)
	}
	defer windows.CloseHandle(event)
	if err := windows.SetEvent(event); err != nil {
		return fmt.Errorf("发送 Tunnel supervisor stop 信号失败: %w", err)
	}
	return nil
}

// markTunnelSupervisorStop 记录一次持久停止请求。调用方持有隧道操作锁，因此和
// launchCloudflared 清理标记、拉起新 supervisor 之间不会交错。
func markTunnelSupervisorStop(runtimeRoot string) error {
	return writeRuntimeText(filepath.Join(runtimeRoot, tunnelSupervisorStopMarkerFile), "stop")
}

// clearTunnelSupervisorStopMarker 只在启动方真正要拉起新一代 supervisor 之前调用。
func clearTunnelSupervisorStopMarker(runtimeRoot string) error {
	if err := os.Remove(filepath.Join(runtimeRoot, tunnelSupervisorStopMarkerFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理 Tunnel supervisor 停止标记失败: %w", err)
	}
	return nil
}

func tunnelSupervisorStopRequested(runtimeRoot string) (bool, error) {
	if _, err := os.Stat(filepath.Join(runtimeRoot, tunnelSupervisorStopMarkerFile)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("读取 Tunnel supervisor 停止标记失败: %w", err)
	}
	return true, nil
}

// resetTunnelSupervisorStop 在拉起 supervisor 之前清掉上一轮遗留的停止信号，作为
// 这一代 supervisor 的启动凭据。调用方必须持有隧道操作锁，保证 reset 与 spawn 之间
// 不会插入新的 stop。
func resetTunnelSupervisorStop(runtimeRoot string) error {
	name, err := windows.UTF16PtrFromString(tunnelSupervisorObjectName("stop", runtimeRoot))
	if err != nil {
		return err
	}
	event, createErr := windows.CreateEvent(nil, 1, 0, name)
	if event == 0 {
		return fmt.Errorf("创建 Tunnel supervisor stop event 失败: %w", createErr)
	}
	defer windows.CloseHandle(event)
	if err := windows.ResetEvent(event); err != nil {
		return fmt.Errorf("重置 Tunnel supervisor stop event 失败: %w", err)
	}
	return nil
}

// recordTunnelSupervisorLaunch 记录刚拉起的 supervisor PID。stop 可能抢在这个进程创建
// mutex / stop event 之前到达，有了这份记录就能等它真正退出，而不是看到一个空窗口就
// 误判停止完成。调用方持有隧道操作锁，因此记录与 spawn 之间不会插入另一次停止。
func recordTunnelSupervisorLaunch(runtimeRoot string, pid int) error {
	return writeRuntimeText(filepath.Join(runtimeRoot, tunnelSupervisorLaunchPIDFile), strconv.Itoa(pid))
}

func clearTunnelSupervisorLaunch(path string, pid int) {
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) != strconv.Itoa(pid) {
		return
	}
	_ = os.Remove(path)
}

func readTunnelSupervisorLaunchPID(runtimeRoot string) (uint32, bool, error) {
	path := filepath.Join(runtimeRoot, tunnelSupervisorLaunchPIDFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
	if err != nil || pid == 0 {
		// 记录损坏时不能据此等待任何进程，直接丢弃。
		_ = os.Remove(path)
		return 0, false, nil
	}
	return uint32(pid), true, nil
}

// waitTunnelSupervisorLaunchExit 等启动方刚拉起的 supervisor 退出。新一代 supervisor
// 拿到 mutex 后会先检查停止信号，所以这里等的是「它看到停止信号并自行退出」的结果。
func waitTunnelSupervisorLaunchExit(ctx context.Context, runtime tunnelRuntime, timeout time.Duration) error {
	launchPath := filepath.Join(runtime.root, tunnelSupervisorLaunchPIDFile)
	pid, found, err := readTunnelSupervisorLaunchPID(runtime.root)
	if err != nil || !found {
		return err
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		_ = os.Remove(launchPath)
		return nil
	}
	if err != nil {
		return fmt.Errorf("打开 Tunnel supervisor 启动进程 %d 失败: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	// PID 可能已经被系统复用：只有确实属于本安装 Core 二进制的进程才值得等待。
	paths, err := coreBinaryPaths(runtime.root, runtime.manifest)
	if err != nil {
		return err
	}
	processPath, pathErr := queryProcessPath(pid)
	if pathErr != nil {
		clearTunnelSupervisorLaunch(launchPath, int(pid))
		return nil
	}
	matched := false
	for _, path := range paths {
		if samePath(processPath, path) {
			matched = true
			break
		}
	}
	if !matched {
		clearTunnelSupervisorLaunch(launchPath, int(pid))
		return nil
	}

	deadline := time.Now().Add(timeout)
	for {
		result, waitErr := windows.WaitForSingleObject(handle, 100)
		if waitErr != nil {
			return fmt.Errorf("等待 Tunnel supervisor 启动进程 %d 失败: %w", pid, waitErr)
		}
		switch result {
		case uint32(windows.WAIT_OBJECT_0):
			clearTunnelSupervisorLaunch(launchPath, int(pid))
			return nil
		case uint32(windows.WAIT_TIMEOUT):
		default:
			return fmt.Errorf("等待 Tunnel supervisor 启动进程返回未知状态: 0x%x", result)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Tunnel supervisor 启动进程 %d 未在 %s 内退出", pid, timeout)
		}
	}
}

func waitTunnelSupervisorStopped(ctx context.Context, runtimeRoot string, timeout time.Duration) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	name, err := windows.UTF16PtrFromString(tunnelSupervisorObjectName("mutex", runtimeRoot))
	if err != nil {
		return err
	}
	mutex, err := windows.OpenMutex(windows.SYNCHRONIZE|windows.MUTEX_MODIFY_STATE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("打开 Tunnel supervisor mutex 失败: %w", err)
	}
	defer windows.CloseHandle(mutex)

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, waitErr := windows.WaitForSingleObject(mutex, 250)
		if waitErr != nil {
			return fmt.Errorf("等待 Tunnel supervisor 停止失败: %w", waitErr)
		}
		switch result {
		case uint32(windows.WAIT_OBJECT_0), uint32(windows.WAIT_ABANDONED):
			_ = windows.ReleaseMutex(mutex)
			return nil
		case uint32(windows.WAIT_TIMEOUT):
		default:
			return fmt.Errorf("等待 Tunnel supervisor 停止返回未知状态: 0x%x", result)
		}
	}
	return fmt.Errorf("Tunnel supervisor 未在 %s 内退出", timeout)
}

func activeTunnelSupervisorPIDForRuntime(runtimeRoot string, manifest Manifest) (uint32, error) {
	// supervisor 在 active pointer 切换后仍可能属于上一代；仅接受同一安装的已知 Core 路径。
	paths, err := coreBinaryPaths(runtimeRoot, manifest)
	if err != nil {
		return 0, err
	}
	return activeTunnelSupervisorPID(runtimeRoot, paths[0], paths[1:]...)
}

func activeTunnelSupervisorPID(runtimeRoot, binaryPath string, otherBinaryPaths ...string) (uint32, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	name, err := windows.UTF16PtrFromString(tunnelSupervisorObjectName("mutex", runtimeRoot))
	if err != nil {
		return 0, err
	}
	mutex, err := windows.OpenMutex(windows.SYNCHRONIZE|windows.MUTEX_MODIFY_STATE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("打开 Tunnel supervisor mutex 失败: %w", err)
	}
	defer windows.CloseHandle(mutex)

	result, waitErr := windows.WaitForSingleObject(mutex, 0)
	if waitErr != nil {
		return 0, fmt.Errorf("检查 Tunnel supervisor mutex 失败: %w", waitErr)
	}
	if result == uint32(windows.WAIT_OBJECT_0) || result == uint32(windows.WAIT_ABANDONED) {
		_ = windows.ReleaseMutex(mutex)
		return 0, nil
	}
	if result != uint32(windows.WAIT_TIMEOUT) {
		return 0, fmt.Errorf("检查 Tunnel supervisor mutex 返回未知状态: 0x%x", result)
	}

	data, err := os.ReadFile(filepath.Join(runtimeRoot, tunnelSupervisorPIDFile))
	if err != nil {
		return 0, fmt.Errorf("读取 Tunnel supervisor PID 失败: %w", err)
	}
	pid64, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
	if err != nil || pid64 == 0 {
		return 0, fmt.Errorf("Tunnel supervisor PID 无效: %q", strings.TrimSpace(string(data)))
	}
	pid := uint32(pid64)
	processPath, err := queryProcessPath(pid)
	if err != nil {
		return 0, fmt.Errorf("读取 Tunnel supervisor 进程路径失败: %w", err)
	}
	for _, path := range append([]string{binaryPath}, otherBinaryPaths...) {
		if samePath(processPath, path) {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("Tunnel supervisor PID %d 指向意外程序: %s", pid, processPath)
}

func tunnelSupervisorObjectName(kind, runtimeRoot string) string {
	root, err := filepath.Abs(runtimeRoot)
	if err != nil {
		root = runtimeRoot
	}
	normalized := strings.ToLower(filepath.Clean(root))
	sum := sha256.Sum256([]byte(normalized))
	return "Local\\AgentDock.Tunnel." + kind + "." + hex.EncodeToString(sum[:12])
}
