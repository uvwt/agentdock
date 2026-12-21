//go:build windows

package desktopruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"github.com/uvwt/agentdock/internal/fs/processlock"
	"github.com/uvwt/agentdock/internal/updateengine"
)

const tunnelSupervisorStallTimeout = time.Minute

// WatchNamedTunnel runs alongside the desktop Core for its lifetime. Cloudflare
// connection recovery remains the child supervisor's responsibility.
func WatchNamedTunnel(ctx context.Context, root string, logger *slog.Logger) {
	watch := namedTunnelCoreWatch{
		owner: func(runtime tunnelRuntime) (uint32, error) {
			return activeTunnelSupervisorPIDForRuntime(runtime.root, runtime.manifest)
		},
		terminate: terminateStalledTunnelSupervisor,
		launch:    recoverNamedTunnelSupervisor,
	}
	ticker := time.NewTicker(defaultTunnelRecoveryTimings().ProbeInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := watch.check(ctx, root, time.Now()); err != nil && ctx.Err() == nil {
			logger.Warn("固定域名隧道监督进程恢复失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type namedTunnelCoreWatch struct {
	owner     func(tunnelRuntime) (uint32, error)
	terminate func(context.Context, tunnelRuntime, uint32) error
	launch    func(context.Context, tunnelRuntime) error
	seenPID   uint32
	firstSeen time.Time
	nextTry   time.Time
	delay     time.Duration
}

func (w *namedTunnelCoreWatch) check(ctx context.Context, root string, now time.Time) error {
	runtime, err := loadTunnelRuntime(ctx, root)
	if err != nil || runtime.mode != "named" {
		return err
	}
	intent, err := namedTunnelIntent(runtime)
	if err != nil || intent != tunnelRunEnabled {
		return err
	}
	owner, err := w.owner(runtime)
	if err != nil {
		return err
	}
	if owner != w.seenPID {
		w.seenPID, w.firstSeen = owner, now
	}
	if owner != 0 && !namedTunnelSupervisorStalled(root, owner, now, w.firstSeen) {
		if now.Sub(w.firstSeen) >= tunnelRetryStableRun {
			w.delay = 0
		}
		return nil
	}
	if now.Before(w.nextTry) || ctx.Err() != nil {
		return nil
	}

	// 使用安装器和更新器已有的进程锁。Core 启动期间允许 trial 提供健康检查，
	// 但只有提交后的 generation 才能启动隧道。
	releaseGuard, ok, err := acquireTunnelTransactionGuard(root)
	if err != nil || !ok {
		return err
	}
	defer releaseGuard()
	lease, acquired, err := processlock.TryAcquire(tunnelOperationLockPath(root))
	if err != nil || !acquired {
		return err
	}
	defer lease.Release()

	// 和 configure / stop / start 串行，防止刚被关闭的隧道被旧状态重新拉起。
	runtime, err = loadTunnelRuntime(ctx, root)
	if err != nil || runtime.mode != "named" || ctx.Err() != nil {
		return err
	}
	// 事务已经提交且当前独占，是唯一适合把旧版 Run 启动项迁移成意图文件的时机。
	if err := migrateLegacyNamedTunnelStartup(runtime); err != nil {
		return err
	}
	intent, err = readNamedTunnelIntent(runtime)
	if err != nil || intent != tunnelRunEnabled {
		return err
	}
	current, err := w.owner(runtime)
	if err != nil || current != owner {
		return err
	}
	if owner != 0 && !namedTunnelSupervisorStalled(root, owner, now, w.firstSeen) {
		return nil
	}
	w.delay = nextTunnelRetryDelay(w.delay, 0)
	w.nextTry = now.Add(w.delay)
	if owner != 0 {
		if err := w.terminate(ctx, runtime, owner); err != nil {
			return fmt.Errorf("回收无响应的隧道监督进程 %d: %w", owner, err)
		}
	}
	return w.launch(ctx, runtime)
}

// acquireTunnelTransactionGuard 拿安装、更新事务锁，并确认当前 active generation 已提交。
// 事务进行中或 generation 还没提交时返回 ok=false：这期间既不能启动隧道，也不能把旧版
// Run 启动项迁移成意图文件，否则更新回滚回旧版本后就丢了开机自启。
func acquireTunnelTransactionGuard(root string) (release func(), ok bool, err error) {
	install, acquired, err := processlock.TryAcquire(filepath.Join(root, "install", "transaction.lock"))
	if err != nil || !acquired {
		return nil, false, err
	}
	update, acquired, err := processlock.TryAcquire(filepath.Join(root, "update", "transaction.lock"))
	if err != nil || !acquired {
		_ = install.Release()
		return nil, false, err
	}
	release = func() {
		_ = update.Release()
		_ = install.Release()
	}
	store, err := updateengine.NewStore(root)
	if err != nil {
		release()
		return nil, false, err
	}
	active, err := store.ReadActive()
	if errors.Is(err, os.ErrNotExist) {
		return release, true, nil
	}
	if err != nil {
		release()
		return nil, false, err
	}
	if active.State != updateengine.StateCommitted {
		release()
		return nil, false, nil
	}
	return release, true, nil
}

func namedTunnelSupervisorStalled(root string, pid uint32, now, firstSeen time.Time) bool {
	snapshot, err := readTunnelHealth(root)
	age := now.Sub(snapshot.ObservedAt)
	if err == nil && snapshot.SupervisorPID == int(pid) && age >= -5*time.Second {
		return age >= tunnelSupervisorStallTimeout
	}
	return now.Sub(firstSeen) >= defaultTunnelRecoveryTimings().StartGrace+tunnelSupervisorStallTimeout
}

func recoverNamedTunnelSupervisor(ctx context.Context, runtime tunnelRuntime) error {
	status := cloudflaredComponentStatus(runtime.root)
	if !status.Ready {
		return fmt.Errorf("Cloudflare Tunnel 组件不可用: %s", status.State)
	}
	// 上一代 supervisor 被强制结束时，清理同一安装中遗留的 cloudflared。
	if err := StopBinaryProcesses(ctx, status.Path, 5*time.Second); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return launchCloudflared(runtime)
}

func terminateStalledTunnelSupervisor(ctx context.Context, runtime tunnelRuntime, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	// 持有句柄并再次核对 mutex 所有者，避免对已复用的 PID 执行终止。
	owner, err := activeTunnelSupervisorPIDForRuntime(runtime.root, runtime.manifest)
	if err != nil || owner == 0 {
		return err
	}
	if owner != pid {
		return fmt.Errorf("Tunnel supervisor PID 已更换为 %d", owner)
	}
	if err := windows.TerminateProcess(process, 1); err != nil {
		return err
	}
	return waitTunnelSupervisorStopped(ctx, runtime.root, 5*time.Second)
}
