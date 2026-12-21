//go:build windows

package desktopruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/uvwt/agentdock/internal/fs/processlock"
	processcontrol "github.com/uvwt/agentdock/internal/process"
)

const (
	quickTunnelProvisionAttemptTimeout = 35 * time.Second
	// Quick Tunnel supervisor 会在 provisioning 失败后自动重试。启动命令的总预算必须覆盖
	// 至少两次 provisioning、第一次退避，以及拿到公网地址后 Core 最坏一次完整重启，再留 10s 调度余量。
	// ready 文件仍然最后写入，不能为了缩短等待而提前暴露尚未被 Core 采用的公网地址。
	quickTunnelStartTimeout = 2*quickTunnelProvisionAttemptTimeout + tunnelRetryInitialDelay + WindowsCoreStartTimeout + 10*time.Second
	namedTunnelStartTimeout = 45 * time.Second
	// stop 需要等刚拉起、还没初始化完的 supervisor 看到停止信号并退出。
	tunnelSupervisorStopTimeout = 10 * time.Second
	// stop 返回前的有界收尾窗口：这段时间内再看到启动迹象就重新发停止信号。
	tunnelStopConfirmTimeout  = 5 * time.Second
	tunnelStopConfirmInterval = 100 * time.Millisecond
	// quick supervisor 观察停止信号的间隔；和 named 监控循环的轮询节奏保持一致。
	quickTunnelStopPollInterval = 250 * time.Millisecond
)

func platformLaunchTunnel(ctx context.Context, runtimeRoot string) error {
	// Win32 mutex 的 owner 是线程而不是进程。supervisor 持有 mutex 的整个生命周期固定在
	// 同一个 OS thread，确保最终 ReleaseMutex 一定由 owner thread 执行。
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()

	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil {
		return err
	}
	if runtime.mode == "none" {
		return nil
	}
	if err := prepareCloudflaredRuntime(ctx, &runtime); err != nil {
		return err
	}

	guard, stale, err := enterTunnelSupervisor(runtime.root)
	if err != nil {
		return err
	}
	if stale {
		// stop 抢在这个进程创建之后、初始化之前到达：直接退出，不能迟到拉起 cloudflared。
		return nil
	}
	if guard == nil {
		// 已有同一 runtime root 的 supervisor；重复 launch 静默退出，由现有实例继续持有 Tunnel。
		return nil
	}
	defer guard.Close()

	logs, err := openProcessLogs(runtime.files.stdoutLog, runtime.files.stderrLog)
	if err != nil {
		return err
	}
	defer logs.Close()
	if runtime.mode == "named" {
		return superviseNamedTunnel(ctx, runtime, logs, guard.stopRequested, defaultNamedTunnelOptions())
	}

	var retryDelay time.Duration
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		stopped, err := guard.stopRequested()
		if err != nil {
			return err
		}
		if stopped {
			return nil
		}

		// 每轮重读 mode/token 等运行状态，避免 supervisor 长驻后继续使用过期配置。
		runtime, err = loadTunnelRuntime(ctx, runtime.root)
		if err != nil {
			return err
		}
		if runtime.mode == "none" {
			return nil
		}
		if err := prepareCloudflaredRuntime(ctx, &runtime); err != nil {
			return err
		}

		startedAt := time.Now()
		runErr := runQuickTunnelRound(ctx, guard.stopRequested, func(runCtx context.Context) error {
			return runCloudflaredOnce(runCtx, runtime, logs)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stopped, err = guard.stopRequested()
		if err != nil {
			return err
		}
		if stopped {
			return nil
		}
		if runErr != nil {
			fmt.Fprintf(logs.stderr, "cloudflared 异常退出: %v\n", runErr)
		} else {
			fmt.Fprintln(logs.stderr, "cloudflared 意外退出，准备自动恢复")
		}

		if runtime.mode == "quick" {
			if err := invalidateQuickTunnelAfterExit(ctx, runtime); err != nil {
				fmt.Fprintf(logs.stderr, "清理失效 Quick Tunnel 状态失败: %v\n", err)
			}
		}

		retryDelay = nextTunnelRetryDelay(retryDelay, time.Since(startedAt))
		fmt.Fprintf(logs.stderr, "将在 %s 后重启 cloudflared\n", retryDelay)
		stopped, err = guard.waitRetry(ctx, retryDelay)
		if err != nil {
			return err
		}
		if stopped {
			return nil
		}
	}
}

// runQuickTunnelRound 跑一轮 quick cloudflared，同时替 supervisor 盯着停止信号。
// named 模式的监控循环会持续检查 stop 并取消子上下文；quick 模式没有这样的循环，
// cloudflared 在跑的整段时间 supervisor 都阻塞在 Wait 上，看不到停止请求。结果 stop
// 等到「启动进程退出」超时（10s）也等不到它退出。这里在每轮开始时启动观察者，发现
// stop 就取消本轮上下文，让 cloudflared 结束、本轮尽快返回。
func runQuickTunnelRound(ctx context.Context, stopRequested func() (bool, error), run func(context.Context) error) error {
	roundCtx, cancelRound := context.WithCancelCause(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(quickTunnelStopPollInterval)
		defer ticker.Stop()
		for {
			stopped, err := stopRequested()
			if err != nil {
				cancelRound(err)
				return
			}
			if stopped {
				cancelRound(errTunnelManuallyStopped)
				return
			}
			select {
			case <-roundCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	runErr := run(roundCtx)
	cancelRound(nil)
	<-watchDone
	return runErr
}

func runCloudflaredOnce(ctx context.Context, runtime tunnelRuntime, logs *processLogs) error {
	logCursors := tunnelLogCursors{}
	var err error
	if runtime.mode == "quick" {
		logCursors, err = captureTunnelLogCursors(runtime.files)
		if err != nil {
			return err
		}
	}

	command, err := cloudflaredCommand(ctx, runtime)
	if err != nil {
		return err
	}
	command.Stdout = logs.stdout
	command.Stderr = logs.stderr
	if err := command.Start(); err != nil {
		return err
	}

	if runtime.mode == "quick" {
		publicURL, readyErr := waitQuickTunnelURL(ctx, runtime, logCursors, quickTunnelProvisionAttemptTimeout)
		if readyErr != nil {
			_ = command.Process.Kill()
			_ = command.Wait()
			return readyErr
		}
		if err := applyQuickTunnelURL(ctx, runtime, publicURL); err != nil {
			_ = command.Process.Kill()
			_ = command.Wait()
			return err
		}
	}
	return command.Wait()
}

func platformTunnelStatus(ctx context.Context, runtimeRoot string) (TunnelStatus, error) {
	// 状态查询保持只读：旧版 Run 启动项由 namedTunnelIntent 实时计算，落盘迁移交给
	// Core 恢复循环和启动流程，在确认没有安装/更新事务后才做。
	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil {
		return TunnelStatus{}, err
	}
	componentStatus := cloudflaredComponentStatus(runtime.root)
	running := false
	if runtime.mode != "none" && componentStatus.Ready {
		runtime.manifest.CloudflaredBinary = componentStatus.Path
		running, err = processRunningAtPath(componentStatus.Path)
		if err != nil {
			return TunnelStatus{}, err
		}
	}
	startupEnabled, err := tunnelAutostartEnabled(runtime)
	if err != nil {
		return TunnelStatus{}, fmt.Errorf("读取 Tunnel 开机启动状态失败: %w", err)
	}
	publicURL, err := readTunnelPublicURL(runtime)
	if err != nil {
		return TunnelStatus{}, err
	}
	ready := runtime.mode == "none"
	if runtime.mode == "quick" {
		ready = running && publicURL != ""
	}
	status := TunnelStatus{
		Mode:             runtime.mode,
		Running:          running,
		Ready:            ready,
		StartupEnabled:   startupEnabled,
		PublicURL:        publicURL,
		DependencyState:  componentStatus.State,
		ComponentVersion: componentStatus.Version,
	}
	if runtime.mode == "named" {
		owner, ownerErr := activeTunnelSupervisorPIDForRuntime(runtime.root, runtime.manifest)
		if ownerErr != nil {
			return TunnelStatus{}, ownerErr
		}
		snapshot, _ := readTunnelHealth(runtime.root)
		childPath := ""
		if snapshot.ProcessPID > 0 {
			childPath, _ = queryProcessPath(uint32(snapshot.ProcessPID))
		}
		applyNamedTunnelHealth(&status, snapshot, time.Now(), int(owner), samePath(childPath, runtime.manifest.CloudflaredBinary))
	}
	return status, nil
}

// tunnelActive 判断隧道现在是否真的在运行。Named Tunnel 以 supervisor 是否存活为准：
// 它正在退避重试时 cloudflared 进程可能是空的，但隧道仍然归它管，不能当成已停止。
func tunnelActive(runtime tunnelRuntime) (bool, error) {
	if runtime.mode == "none" {
		return false, nil
	}
	if runtime.mode == "named" {
		owner, err := activeTunnelSupervisorPIDForRuntime(runtime.root, runtime.manifest)
		if err != nil {
			return false, err
		}
		if owner != 0 {
			return true, nil
		}
	}
	binary := strings.TrimSpace(runtime.manifest.CloudflaredBinary)
	if binary == "" {
		binary = cloudflaredComponentStatus(runtime.root).Path
	}
	if binary == "" {
		return false, nil
	}
	return processRunningAtPath(binary)
}

func platformTunnelAction(ctx context.Context, runtimeRoot, action string) error {
	lease, err := processlock.Acquire(ctx, tunnelOperationLockPath(runtimeRoot))
	if err != nil {
		return err
	}
	defer lease.Release()
	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil {
		return err
	}
	switch action {
	case "start":
		// 只有用户主动启动（托盘、CLI）才会改动运行意图；stop 走 pauseNamedTunnel。
		if err := prepareNamedTunnelUserStart(runtime); err != nil {
			return err
		}
		return startTunnel(ctx, runtime)
	case "stop":
		if runtime.mode == "named" {
			if err := pauseNamedTunnel(runtime); err != nil {
				return err
			}
		}
		return stopTunnel(ctx, runtime)
	case "restart":
		if runtime.mode == "quick" {
			return regenerateQuickTunnel(ctx, runtime)
		}
		if err := prepareNamedTunnelUserStart(runtime); err != nil {
			return err
		}
		if err := stopTunnel(ctx, runtime); err != nil {
			return err
		}
		return startTunnel(ctx, runtime)
	case "regenerate":
		if runtime.mode != "quick" {
			return errors.New("只有临时地址模式可以重新生成 Quick Tunnel")
		}
		return regenerateQuickTunnel(ctx, runtime)
	default:
		return fmt.Errorf("不支持的 Tunnel 操作：%s", action)
	}
}

// QuiesceWindowsTunnel stops the running processes during an update. The
// arbiter holds the update lock until commit or rollback, so Core waits.
func QuiesceWindowsTunnel(ctx context.Context, runtimeRoot string) error {
	lease, err := processlock.Acquire(ctx, tunnelOperationLockPath(runtimeRoot))
	if err != nil {
		return err
	}
	defer lease.Release()
	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil {
		return err
	}
	return stopTunnel(ctx, runtime)
}

func pauseNamedTunnel(runtime tunnelRuntime) error {
	intent, err := readNamedTunnelIntent(runtime)
	if err != nil || intent == tunnelRunDisabled {
		return err
	}
	if err := writeNamedTunnelIntent(runtime, tunnelRunStopped); err != nil {
		return err
	}
	return retireNamedTunnelRunValue(runtime)
}

type tunnelLogCursors struct {
	stdout tunnelLogCursor
	stderr tunnelLogCursor
}

func captureTunnelLogCursors(files tunnelFiles) (tunnelLogCursors, error) {
	stdout, err := captureTunnelLogCursor(files.stdoutLog)
	if err != nil {
		return tunnelLogCursors{}, fmt.Errorf("记录 cloudflared stdout 日志位置失败: %w", err)
	}
	stderr, err := captureTunnelLogCursor(files.stderrLog)
	if err != nil {
		return tunnelLogCursors{}, fmt.Errorf("记录 cloudflared stderr 日志位置失败: %w", err)
	}
	return tunnelLogCursors{stdout: stdout, stderr: stderr}, nil
}

func startTunnel(ctx context.Context, runtime tunnelRuntime) error {
	if runtime.mode == "none" {
		return nil
	}
	if strings.TrimSpace(runtime.manifest.CloudflaredBinary) == "" {
		if err := prepareCloudflaredRuntime(ctx, &runtime); err != nil {
			return err
		}
	}
	// 这里只负责把进程拉起来，不改用户的运行意图：保存配置、回滚、Core 重启和升级恢复
	// 都会走到这里，它们不能把手动停止的隧道重新变成开启。显式启动的意图在
	// platformTunnelAction 里单独处理。

	running, err := processRunningAtPath(runtime.manifest.CloudflaredBinary)
	if err != nil {
		return err
	}
	supervisorPID, err := activeTunnelSupervisorPIDForRuntime(runtime.root, runtime.manifest)
	if err != nil {
		return err
	}
	if running && supervisorPID != 0 {
		if runtime.mode == "quick" {
			return waitQuickTunnelReady(ctx, runtime, quickTunnelStartTimeout)
		}
		cursors, err := captureTunnelLogCursors(runtime.files)
		if err != nil {
			return err
		}
		return waitNamedTunnelReady(ctx, runtime, cursors, namedTunnelStartTimeout)
	}

	if running {
		// 升级或旧版本可能留下没有 supervisor 的孤立 cloudflared；重新纳入统一生命周期。
		if err := StopBinaryProcesses(ctx, runtime.manifest.CloudflaredBinary, 15*time.Second); err != nil {
			return fmt.Errorf("停止未受管 cloudflared 失败: %w", err)
		}
	}
	if supervisorPID != 0 {
		// supervisor 可能正处于退避期。显式 start 应立即重试，而不是继续等待旧退避计时。
		if err := signalTunnelSupervisorStop(runtime.root); err != nil {
			return err
		}
		if err := waitTunnelSupervisorStopped(ctx, runtime.root, 10*time.Second); err != nil {
			return err
		}
	}

	var namedLogCursors tunnelLogCursors
	if runtime.mode == "quick" {
		// 旧临时地址在新进程真正拿到 URL 前不能继续暴露为 ready。
		if err := clearActivePublicURL(runtime.files); err != nil {
			return err
		}
		if err := runtime.updateManifest("none", ""); err != nil {
			return err
		}
	} else {
		// Named Tunnel 不能只看 cloudflared 瞬时进程存在。无效 Token 会让 supervisor
		// 不断拉起一个很快退出的进程；只接受本次启动后真正注册连接的日志证据。
		namedLogCursors, err = captureTunnelLogCursors(runtime.files)
		if err != nil {
			return err
		}
	}
	if err := launchCloudflared(runtime); err != nil {
		return err
	}
	if err := waitCloudflaredRunning(ctx, runtime.manifest.CloudflaredBinary, 20*time.Second); err != nil {
		return err
	}
	if runtime.mode == "quick" {
		return waitQuickTunnelReady(ctx, runtime, quickTunnelStartTimeout)
	}
	return waitNamedTunnelReady(ctx, runtime, namedLogCursors, namedTunnelStartTimeout)
}

// stopTunnel 的顺序是：先落下停止信号（事件还不存在时也要建出来并置位），再等刚拉起、
// 可能还没建好 mutex/stop event 的 supervisor 自行退出，最后收掉 cloudflared 并做有界确认。
// 这几步都不能省：少等一步就会在启动窗口里误报停止成功，随后迟到进程又把 cloudflared 拉起。
func stopTunnel(ctx context.Context, runtime tunnelRuntime) error {
	if err := signalTunnelSupervisorStop(runtime.root); err != nil {
		return err
	}
	if err := waitTunnelSupervisorLaunchExit(ctx, runtime, tunnelSupervisorStopTimeout); err != nil {
		return err
	}
	for _, path := range cloudflaredStopCandidates(runtime) {
		if err := StopBinaryProcesses(ctx, path, 15*time.Second); err != nil {
			return fmt.Errorf("停止 cloudflared 失败 (%s): %w", path, err)
		}
	}
	if err := waitTunnelSupervisorStopped(ctx, runtime.root, 15*time.Second); err != nil {
		return err
	}
	return confirmTunnelStopped(ctx, runtime)
}

// confirmTunnelStopped 有界确认停止结果：返回成功后不能再有 supervisor 或 cloudflared。
// 收尾窗口内一旦又看到启动迹象，就重新发停止信号并继续等，直到确认干净或超时失败。
func confirmTunnelStopped(ctx context.Context, runtime tunnelRuntime) error {
	deadline := time.Now().Add(tunnelStopConfirmTimeout)
	for {
		owner, ownerErr := activeTunnelSupervisorPIDForRuntime(runtime.root, runtime.manifest)
		cloudflaredRunning := false
		for _, path := range cloudflaredStopCandidates(runtime) {
			running, err := processRunningAtPath(path)
			if err != nil {
				return err
			}
			if running {
				cloudflaredRunning = true
				break
			}
		}
		if ownerErr == nil && owner == 0 && !cloudflaredRunning {
			return nil
		}
		if time.Now().After(deadline) {
			switch {
			case ownerErr != nil:
				return fmt.Errorf("停止后仍读取到 Tunnel supervisor 状态: %w", ownerErr)
			case owner != 0:
				return fmt.Errorf("停止后 Tunnel supervisor %d 仍然存活", owner)
			default:
				return errors.New("停止后仍有 cloudflared 进程存活")
			}
		}
		if err := signalTunnelSupervisorStop(runtime.root); err != nil {
			return err
		}
		for _, path := range cloudflaredStopCandidates(runtime) {
			if err := StopBinaryProcesses(ctx, path, 5*time.Second); err != nil {
				return fmt.Errorf("停止 cloudflared 失败 (%s): %w", path, err)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tunnelStopConfirmInterval):
		}
	}
}

func regenerateQuickTunnel(ctx context.Context, runtime tunnelRuntime) error {
	if err := stopTunnel(ctx, runtime); err != nil {
		return err
	}
	if err := clearActivePublicURL(runtime.files); err != nil {
		return err
	}
	if err := runtime.updateManifest("none", ""); err != nil {
		return err
	}
	// 清掉旧公网地址后先重启核心，避免新地址准备期间继续使用失效的 OAuth Origin。
	if err := platformServiceAction(ctx, runtime.root, "restart"); err != nil {
		return err
	}
	return startTunnel(ctx, runtime)
}

func launchCloudflared(runtime tunnelRuntime) error {
	// Windows 不能把轮转 writer 直接交给脱离父进程的 cloudflared；因此先启动一个
	// 长驻的 AgentDock tunnel launch 监督进程，由它持有 cloudflared 并实时轮转日志。
	// Installer trial 期间 stable shim 会拒绝未提交 generation，因此和 Core 启动一样，
	// 直接绑定当前 active generation，避免 supervisor 在 commit 前绕回 shim 失败。
	supervisorBinary := ActiveCoreBinary(runtime.root, runtime.manifest)
	command := exec.Command(supervisorBinary, "tunnel", "launch", "--runtime-root", runtime.root)
	command.Dir = runtime.root
	command.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	processcontrol.Configure(command)
	// 拉起前清掉上一轮遗留的停止信号和持久停止标记，作为这一代 supervisor 的启动凭据；
	// 如果 stop 在进程创建之后、初始化之前到达，它会重新落下标记并被 supervisor 看到。
	if err := resetTunnelSupervisorStop(runtime.root); err != nil {
		return err
	}
	if err := clearTunnelSupervisorStopMarker(runtime.root); err != nil {
		return err
	}
	if runtime.mode == "named" {
		// Core 可能以管理员身份运行。隧道保持安装用户的普通权限，
		// 也不继承 Core 已加载的 MCP 和 OAuth 凭据。
		command.Env = os.Environ()
		for _, name := range managedCoreEnvironment {
			command.Env = environmentWithout(command.Env, name)
		}
		command.Env = environmentWithout(command.Env, "TUNNEL_TOKEN")
		userToken, err := namedTunnelUserToken()
		if err != nil {
			return err
		}
		if userToken != 0 {
			defer userToken.Close()
			command.SysProcAttr.Token = syscall.Token(userToken)
		}
	}
	if err := command.Start(); err != nil {
		return fmt.Errorf("启动 cloudflared 监督进程失败: %w", err)
	}
	if err := recordTunnelSupervisorLaunch(runtime.root, command.Process.Pid); err != nil {
		_ = command.Process.Kill()
		return err
	}
	if err := command.Process.Release(); err != nil {
		return fmt.Errorf("释放 cloudflared 监督进程句柄失败: %w", err)
	}
	return nil
}

func namedTunnelUserToken() (windows.Token, error) {
	// TokenElevationTypeFull 表示存在一对 UAC 令牌。Default 账号只有一个
	// 令牌，原登录启动项也是以同一令牌运行。
	const tokenElevationTypeFull = 2
	token := windows.GetCurrentProcessToken()
	var kind, length uint32
	if err := windows.GetTokenInformation(token, windows.TokenElevationType, (*byte)(unsafe.Pointer(&kind)), uint32(unsafe.Sizeof(kind)), &length); err != nil {
		return 0, fmt.Errorf("读取隧道启动令牌类型失败: %w", err)
	}
	if kind != tokenElevationTypeFull {
		return 0, nil
	}
	userToken, err := token.GetLinkedToken()
	if err != nil {
		return 0, fmt.Errorf("获取隧道的普通权限用户令牌失败: %w", err)
	}
	if userToken.IsElevated() {
		_ = userToken.Close()
		return 0, errors.New("无法以普通权限启动固定域名隧道")
	}
	return userToken, nil
}

func cloudflaredCommand(ctx context.Context, runtime tunnelRuntime) (*exec.Cmd, error) {
	arguments, err := prepareCloudflaredTunnelArgs(runtime.root)
	if err != nil {
		return nil, err
	}
	environment := environmentWithout(os.Environ(), "TUNNEL_TOKEN")
	if runtime.mode == "quick" {
		arguments = append(arguments, "--url", fmt.Sprintf("http://127.0.0.1:%d", runtime.settings.Port))
	} else {
		token, err := readProtectedText(runtime.files.token, tunnelTokenEntropy)
		if err != nil {
			return nil, fmt.Errorf("读取 Cloudflare Tunnel Token 失败: %w", err)
		}
		if strings.TrimSpace(token) == "" {
			return nil, errors.New("固定域名模式没有保存 Cloudflare Tunnel Token")
		}
		environment = append(environment, "TUNNEL_TOKEN="+token)
		arguments = append(arguments, "run")
	}
	command := exec.CommandContext(ctx, runtime.manifest.CloudflaredBinary, arguments...)
	command.Env = environment
	command.Dir = runtime.root
	processcontrol.Configure(command)
	return command, nil
}

func applyQuickTunnelURL(ctx context.Context, runtime tunnelRuntime, publicURL string) error {
	if err := writeRuntimeText(runtime.files.serverURL, publicURL); err != nil {
		return err
	}
	if err := platformServiceAction(ctx, runtime.root, "restart"); err != nil {
		return err
	}
	if err := runtime.updateManifest("quick", publicURL); err != nil {
		return err
	}
	// ready 文件最后写入，保证桌面端读到地址时核心已经采用新 OAuth Origin。
	return writeRuntimeText(runtime.files.quickURL, publicURL)
}

func invalidateQuickTunnelAfterExit(ctx context.Context, runtime tunnelRuntime) error {
	readyURL, err := readTrimmedText(runtime.files.quickURL)
	if err != nil {
		return err
	}
	if readyURL == "" {
		return nil
	}
	if err := clearActivePublicURL(runtime.files); err != nil {
		return err
	}
	if err := runtime.updateManifest("none", ""); err != nil {
		return err
	}
	// 已对外发布过的 Quick URL 一旦失效，先让 Core 丢弃旧 OAuth Origin，再等待新 URL。
	return platformServiceAction(ctx, runtime.root, "restart")
}

const namedTunnelInvalidTokenMarker = "Provided Tunnel token is not valid."

func waitNamedTunnelReady(ctx context.Context, runtime tunnelRuntime, cursors tunnelLogCursors, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	logs := []struct {
		path   string
		cursor tunnelLogCursor
	}{
		{path: runtime.files.stdoutLog, cursor: cursors.stdout},
		{path: runtime.files.stderrLog, cursor: cursors.stderr},
	}
	for time.Now().Before(deadline) {
		for _, log := range logs {
			data, err := readTunnelLogSince(log.path, log.cursor)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
				continue
			}
			if bytes.Contains(data, []byte(namedTunnelInvalidTokenMarker)) {
				return fmt.Errorf("Named Tunnel Token 无效: %s", tunnelLogSummary(runtime.files))
			}
		}
		status, err := platformTunnelStatus(ctx, runtime.root)
		if err != nil {
			return err
		}
		if status.Ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("Named Tunnel 未在 %s 内注册连接: %s", timeout, tunnelLogSummary(runtime.files))
}

func waitQuickTunnelReady(ctx context.Context, runtime tunnelRuntime, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		readyURL, err := readTrimmedText(runtime.files.quickURL)
		if err != nil {
			return err
		}
		if readyURL != "" {
			running, err := processRunningAtPath(runtime.manifest.CloudflaredBinary)
			if err != nil {
				return err
			}
			if running {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("Quick Tunnel 未在 %s 内进入 ready: %s", timeout, tunnelLogSummary(runtime.files))
}

func waitQuickTunnelURL(ctx context.Context, runtime tunnelRuntime, cursors tunnelLogCursors, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	logs := []struct {
		path   string
		cursor tunnelLogCursor
	}{
		{path: runtime.files.stdoutLog, cursor: cursors.stdout},
		{path: runtime.files.stderrLog, cursor: cursors.stderr},
	}
	for time.Now().Before(deadline) {
		for _, log := range logs {
			data, err := readTunnelLogSince(log.path, log.cursor)
			if err == nil {
				if publicURL := findQuickTunnelURL(data); publicURL != "" {
					return publicURL, nil
				}
			}
		}
		running, err := processRunningAtPath(runtime.manifest.CloudflaredBinary)
		if err != nil {
			return "", err
		}
		if !running {
			return "", fmt.Errorf("cloudflared 在生成临时地址前退出: %s", tunnelLogSummary(runtime.files))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("cloudflared 未在 %s 内生成 trycloudflare.com 临时地址: %s", timeout, tunnelLogSummary(runtime.files))
}

func waitCloudflaredRunning(ctx context.Context, binaryPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		running, err := processRunningAtPath(binaryPath)
		if err != nil {
			return err
		}
		if running {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("cloudflared 未保持运行: %s", binaryPath)
}

func readTunnelPublicURL(runtime tunnelRuntime) (string, error) {
	if runtime.mode == "none" {
		return "", nil
	}
	if runtime.mode == "quick" {
		return readTrimmedText(runtime.files.quickURL)
	}
	return readTrimmedText(runtime.files.serverURL)
}

func environmentWithout(environment []string, name string) []string {
	prefix := strings.ToUpper(name) + "="
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		if strings.HasPrefix(strings.ToUpper(entry), prefix) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func tunnelLogSummary(files tunnelFiles) string {
	for _, path := range []string{files.stderrLog, files.stdoutLog} {
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			continue
		}
		if len(data) > 2048 {
			data = data[len(data)-2048:]
		}
		return strings.TrimSpace(string(data))
	}
	return "日志为空"
}
