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
		intent, err := readNamedTunnelIntent(runtime)
		return intent == tunnelRunEnabled, err
	}
	return runValuePresent(defaultString(runtime.manifest.CloudflaredStartupValueName, "AgentDockCloudflared"))
}

func retireNamedTunnelRunValue(runtime tunnelRuntime) error {
	name := defaultString(runtime.manifest.CloudflaredStartupValueName, "AgentDockCloudflared")
	command, err := tunnelStartupCommand(runtime.manifest, runtime.root)
	if err != nil {
		return err
	}
	return removeRunValueIfMatches(name, command)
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
