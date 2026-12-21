//go:build windows

package desktopruntime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/uvwt/agentdock/internal/fs/processlock"
)

func platformSetTunnelAutostart(ctx context.Context, runtimeRoot string, enabled bool) error {
	lease, err := processlock.Acquire(ctx, tunnelOperationLockPath(runtimeRoot))
	if err != nil {
		return err
	}
	defer lease.Release()
	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil {
		return err
	}
	return setTunnelAutostart(runtime, enabled)
}

const (
	tunnelRunEnabled  = "enabled"
	tunnelRunStopped  = "stopped"
	tunnelRunDisabled = "disabled"
)

func tunnelOperationLockPath(root string) string {
	return filepath.Join(root, "tunnel-operation.lock")
}

func readNamedTunnelIntent(runtime tunnelRuntime) (string, error) {
	state, err := readTrimmedText(filepath.Join(runtime.root, "named-tunnel-intent.txt"))
	if err != nil {
		return "", err
	}
	switch state {
	case "", tunnelRunEnabled, tunnelRunStopped, tunnelRunDisabled:
		return state, nil
	default:
		return "", fmt.Errorf("无法识别固定域名隧道的运行设置")
	}
}

func writeNamedTunnelIntent(runtime tunnelRuntime, state string) error {
	return writeRuntimeText(filepath.Join(runtime.root, "named-tunnel-intent.txt"), state)
}

// namedTunnelIntent 返回 Named Tunnel 当前的运行设置。意图文件是唯一权威来源；文件缺失
// 说明是还没迁移的旧安装，这时只把确实属于当前安装的 Run 启动项算作开启，未知启动项
// 和关闭状态都不会被当成开启。
func namedTunnelIntent(runtime tunnelRuntime) (string, error) {
	intent, err := readNamedTunnelIntent(runtime)
	if err != nil || intent != "" {
		return intent, err
	}
	legacy, err := legacyNamedTunnelStartupMatches(runtime)
	if err != nil || !legacy {
		return "", err
	}
	return tunnelRunEnabled, nil
}

// migrateLegacyNamedTunnelStartup 把只有旧版 HKCU Run 启动项的 Named Tunnel 迁移到意图
// 文件。迁移幂等：已经有意图文件时说明用户做过明确选择，直接返回，绝不用 Run 值覆盖。
// 只有 Run 命令确实属于当前安装（可执行文件在当前安装里、--runtime-root 就是当前运行
// 目录）才认领为 enabled 并删掉那条 Run 值；其他安装和无法识别的启动项既不当作开启，
// 也不会被删除。
func migrateLegacyNamedTunnelStartup(runtime tunnelRuntime) error {
	if runtime.mode != "named" {
		return nil
	}
	intent, err := readNamedTunnelIntent(runtime)
	if err != nil || intent != "" {
		return err
	}
	legacy, err := legacyNamedTunnelStartupMatches(runtime)
	if err != nil || !legacy {
		return err
	}
	if err := writeNamedTunnelIntent(runtime, tunnelRunEnabled); err != nil {
		return err
	}
	return retireNamedTunnelRunValue(runtime)
}

// migrateLegacyNamedTunnelStartupWhenIdle 只在没有安装/更新事务进行时落盘迁移。更新试用
// 期里新版本可能被回滚，回滚回去的旧版本只认 Run 启动项，所以迁移必须等事务彻底结束
// （active generation 已提交且事务锁空闲）再做。
func migrateLegacyNamedTunnelStartupWhenIdle(ctx context.Context, runtimeRoot string) error {
	release, ok, err := acquireTunnelTransactionGuard(runtimeRoot)
	if err != nil || !ok {
		return err
	}
	defer release()
	lease, acquired, err := processlock.TryAcquire(tunnelOperationLockPath(runtimeRoot))
	if err != nil || !acquired {
		return err
	}
	defer lease.Release()
	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil || runtime.mode != "named" {
		return err
	}
	return migrateLegacyNamedTunnelStartup(runtime)
}

// prepareNamedTunnelUserStart 处理用户主动启动（托盘、CLI tunnel start）的运行意图。
// 之前手动停掉的 (stopped) 恢复成 enabled，Core 会继续自动恢复它；用户明确关闭了开机
// 自启的 (disabled) 保持关闭，这次启动只是一次性的，Core 重启或重新开机都不会自己起来。
func prepareNamedTunnelUserStart(runtime tunnelRuntime) error {
	if runtime.mode != "named" {
		return nil
	}
	intent, err := readNamedTunnelIntent(runtime)
	if err != nil || intent == tunnelRunEnabled || intent == tunnelRunDisabled {
		return err
	}
	return setTunnelAutostart(runtime, true)
}

func setTunnelAutostart(runtime tunnelRuntime, enabled bool) error {
	name := defaultString(runtime.manifest.CloudflaredStartupValueName, "AgentDockCloudflared")
	if runtime.mode == "named" {
		state := tunnelRunDisabled
		if enabled {
			state = tunnelRunEnabled
		}
		if err := writeNamedTunnelIntent(runtime, state); err != nil {
			return err
		}
		return retireNamedTunnelRunValue(runtime)
	}
	if !enabled {
		return retireNamedTunnelRunValue(runtime)
	}
	command, err := tunnelStartupCommand(runtime.manifest, runtime.root)
	if err != nil {
		return err
	}
	return setRunValue(name, command)
}

func tunnelAutostartEnabled(runtime tunnelRuntime) (bool, error) {
	if runtime.mode == "named" {
		intent, err := namedTunnelIntent(runtime)
		return intent == tunnelRunEnabled, err
	}
	return runValuePresent(defaultString(runtime.manifest.CloudflaredStartupValueName, "AgentDockCloudflared"))
}

// retireNamedTunnelRunValue 只删掉属于当前安装的那条 Run 值：另一个安装可能共用同一个
// 默认值名，它写的是别的运行目录，不能顺手删掉。
func retireNamedTunnelRunValue(runtime tunnelRuntime) error {
	name := defaultString(runtime.manifest.CloudflaredStartupValueName, "AgentDockCloudflared")
	command, err := readRunValue(name)
	if err != nil || command == "" {
		return err
	}
	ours, err := tunnelStartupCommandMatches(runtime, command)
	if err != nil || !ours {
		return err
	}
	return removeRunValueIfMatches(name, command)
}

// legacyNamedTunnelStartupMatches 判断旧版写在 HKCU Run 里的启动项是不是当前安装的隧道。
// 旧版本 Named 和 Quick 都只写这一个 Run 值，没有任何意图文件。
func legacyNamedTunnelStartupMatches(runtime tunnelRuntime) (bool, error) {
	name := defaultString(runtime.manifest.CloudflaredStartupValueName, "AgentDockCloudflared")
	command, err := readRunValue(name)
	if err != nil || command == "" {
		return false, err
	}
	return tunnelStartupCommandMatches(runtime, command)
}

// tunnelStartupCommandMatches 只承认当前安装的启动命令：可执行文件要在当前安装目录里，
// --runtime-root 必须是当前运行目录，而且要确实是启动隧道的那条命令。
func tunnelStartupCommandMatches(runtime tunnelRuntime, command string) (bool, error) {
	expected, err := tunnelStartupCommand(runtime.manifest, runtime.root)
	if err != nil {
		return false, err
	}
	if strings.EqualFold(strings.TrimSpace(command), expected) {
		return true, nil
	}
	arguments := splitWindowsArguments(command)
	if len(arguments) < 4 {
		return false, nil
	}
	runtimeRoot := ""
	for index := 0; index+1 < len(arguments); index++ {
		if strings.EqualFold(arguments[index], "--runtime-root") {
			runtimeRoot = arguments[index+1]
		}
	}
	if runtimeRoot == "" || !samePath(runtimeRoot, runtime.root) {
		return false, nil
	}
	if !tunnelStartupArguments(arguments[1:]) {
		return false, nil
	}
	binary := arguments[0]
	if binary != "" && (samePath(binary, runtime.manifest.TrayBinary) || samePath(binary, runtime.manifest.AgentDockBinary)) {
		return true, nil
	}
	// 升级后 manifest 里的二进制路径可能已经指向新的 generation，旧启动项里还是同一个
	// 安装目录下的托盘或主程序；只要还在当前安装目录里就仍属于当前安装。
	base := strings.ToLower(filepath.Base(binary))
	return (base == "agentdock-tray.exe" || base == "agentdock.exe") && pathWithinRoot(runtime.root, binary), nil
}

func tunnelStartupArguments(arguments []string) bool {
	for index, argument := range arguments {
		if strings.EqualFold(argument, "--start-tunnel") {
			return true
		}
		if strings.EqualFold(argument, "tunnel") && index+1 < len(arguments) && strings.EqualFold(arguments[index+1], "start") {
			return true
		}
	}
	return false
}

// splitWindowsArguments 按 Windows 命令行习惯拆分引号参数，只用于识别自己写出去的启动
// 命令，不追求覆盖 cmd.exe 的全部转义规则。
func splitWindowsArguments(command string) []string {
	var arguments []string
	var current strings.Builder
	quoted := false
	flush := func() {
		if current.Len() > 0 {
			arguments = append(arguments, current.String())
			current.Reset()
		}
	}
	for _, r := range command {
		switch {
		case r == '"':
			quoted = !quoted
		case (r == ' ' || r == '\t') && !quoted:
			flush()
		default:
			current.WriteRune(r)
		}
	}
	flush()
	return arguments
}

func tunnelStartupCommand(manifest Manifest, runtimeRoot string) (string, error) {
	if strings.TrimSpace(manifest.TrayBinary) != "" {
		return quoteWindowsArgument(manifest.TrayBinary) + " --start-tunnel --runtime-root " + quoteWindowsArgument(runtimeRoot), nil
	}
	if strings.TrimSpace(manifest.AgentDockBinary) == "" {
		return "", errors.New("Windows runtime manifest 缺少 agentdock_binary")
	}
	return quoteWindowsArgument(manifest.AgentDockBinary) + " tunnel start --runtime-root " + quoteWindowsArgument(runtimeRoot), nil
}
