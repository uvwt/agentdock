//go:build windows

package desktopruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	agentconfig "github.com/uvwt/agentdock/internal/config"
	"github.com/uvwt/agentdock/internal/fs/atomicfile"
	"github.com/uvwt/agentdock/internal/fs/processlock"
	toolbrowser "github.com/uvwt/agentdock/internal/tool/browser"
)

type fileSnapshot struct {
	path   string
	data   []byte
	mode   os.FileMode
	exists bool
}

func snapshotFile(path string) (fileSnapshot, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{path: path}, nil
	}
	if err != nil {
		return fileSnapshot{}, err
	}
	if !info.Mode().IsRegular() {
		return fileSnapshot{}, fmt.Errorf("配置文件不是普通文件: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	return fileSnapshot{path: path, data: data, mode: info.Mode().Perm(), exists: true}, nil
}

func restoreSnapshots(snapshots []fileSnapshot) error {
	var restoreErr error
	for _, snapshot := range snapshots {
		if snapshot.exists {
			mode := snapshot.mode
			if mode == 0 {
				mode = 0o600
			}
			if err := atomicfile.Write(snapshot.path, snapshot.data, mode); err != nil {
				restoreErr = errors.Join(restoreErr, err)
			}
		} else if err := os.Remove(snapshot.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			restoreErr = errors.Join(restoreErr, err)
		}
	}
	return restoreErr
}

func platformUpdateConfig(ctx context.Context, request ConfigUpdateRequest) error {
	if request.BrowserEnabled && request.BrowserCDPURL == "" && !request.BrowserReuseExistingCDP {
		if _, err := toolbrowser.FindExecutable("", toolbrowser.BrowserAuto); err != nil {
			return fmt.Errorf("未检测到受支持的 Chrome、Chromium 或 Microsoft Edge，且未配置外部 CDP: %w", err)
		}
	}
	// 保存设置会重写配置文件、重启 Core 并可能重启隧道，整个过程必须和 configure /
	// start / stop 串行，否则中途的 stop 或 start 会踩到半保存状态。
	lease, err := processlock.Acquire(ctx, tunnelOperationLockPath(request.RuntimeRoot))
	if err != nil {
		return err
	}
	defer lease.Release()
	runtime, err := loadTunnelRuntime(ctx, request.RuntimeRoot)
	if err != nil {
		return err
	}
	acpProfiles := append([]agentconfig.ACPProfile(nil), request.ACPProfiles...)
	if request.ACPEnabled {
		for index := range acpProfiles {
			profile := &acpProfiles[index]
			if !profile.Enabled {
				continue
			}
			adapter, resolveErr := resolveDesktopACPAdapter(profile.Kind, runtime.root, profile.Command, profile.Args)
			if resolveErr != nil {
				return fmt.Errorf("解析 ACP Profile %s Adapter 失败: %w", profile.ID, resolveErr)
			}
			profile.Command = adapter.Command
			profile.Args = append([]string(nil), adapter.Args...)
		}
	}
	acpDefaultProfile := request.ACPDefaultProfile
	if acpDefaultProfile == "" {
		for _, profile := range acpProfiles {
			if profile.Enabled {
				acpDefaultProfile = profile.ID
				break
			}
		}
	}
	settingsPath := filepath.Join(runtime.root, "control-panel-settings.json")
	snapshotPaths := []string{
		settingsPath,
		runtime.files.manifest,
		runtime.files.serverURL,
		runtime.files.quickURL,
	}
	snapshots := make([]fileSnapshot, 0, len(snapshotPaths))
	for _, path := range snapshotPaths {
		snapshot, snapshotErr := snapshotFile(path)
		if snapshotErr != nil {
			return fmt.Errorf("备份配置失败: %w", snapshotErr)
		}
		snapshots = append(snapshots, snapshot)
	}

	// 记住保存前隧道是否真的在运行：只有本来就在运行的隧道才在 Core 重启后恢复，
	// 用户手动停掉的不能因为保存一次设置或回滚就重新开放公网入口。
	tunnelWasActive, err := tunnelActive(runtime)
	if err != nil {
		return err
	}
	if err := stopTunnel(ctx, runtime); err != nil {
		return err
	}
	rollback := func(cause error) error {
		restoreErr := restoreSnapshots(snapshots)
		oldRuntime, loadErr := loadTunnelRuntime(ctx, request.RuntimeRoot)
		if loadErr == nil {
			_ = platformServiceAction(ctx, oldRuntime.root, "restart")
			// 回滚同样只恢复原来的运行状态，不改运行意图。
			_ = restoreTunnelAfterCoreRestart(ctx, oldRuntime, tunnelWasActive)
		}
		if restoreErr != nil {
			return fmt.Errorf("%w；同时恢复配置失败: %v", cause, restoreErr)
		}
		return cause
	}

	settings := controlPanelSettings{
		Port:                    request.Port,
		LogLevel:                request.LogLevel,
		OAuthAccessTokenTTL:     request.OAuthAccessTokenTTL,
		MCPAppsMode:             request.MCPAppsMode,
		BrowserEnabled:          request.BrowserEnabled,
		BrowserCDPURL:           request.BrowserCDPURL,
		BrowserReuseExistingCDP: request.BrowserReuseExistingCDP,
		ACPEnabled:              request.ACPEnabled,
		ACPProfiles:             acpProfiles,
		ACPDefaultProfile:       acpDefaultProfile,
		ACPMaxConcurrentPrompts: request.ACPMaxConcurrentPrompts,
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return rollback(err)
	}
	data = append(data, '\n')
	if err := atomicfile.Write(settingsPath, data, 0o600); err != nil {
		return rollback(fmt.Errorf("保存控制面板设置失败: %w", err))
	}

	runtime.settings = settings
	publicURL := ""
	manifestMode := runtime.mode
	switch runtime.mode {
	case "quick":
		if err := clearActivePublicURL(runtime.files); err != nil {
			return rollback(err)
		}
		manifestMode = "none"
	case "named":
		publicURL, err = readTrimmedText(runtime.files.namedServerURL)
		if err != nil {
			return rollback(err)
		}
	}
	if err := runtime.updateManifest(manifestMode, publicURL); err != nil {
		return rollback(err)
	}
	if err := platformServiceAction(ctx, runtime.root, "restart"); err != nil {
		return rollback(err)
	}
	if err := restoreTunnelAfterCoreRestart(ctx, runtime, tunnelWasActive); err != nil {
		return rollback(err)
	}
	return nil
}

// restoreTunnelAfterCoreRestart 只在保存设置前隧道本来就在运行时才把它带回运行态，
// 并且不改任何运行意图：手动停止的保持停止，关闭了开机自启的仍然只是一次性运行。
func restoreTunnelAfterCoreRestart(ctx context.Context, runtime tunnelRuntime, wasActive bool) error {
	if !wasActive || runtime.mode == "none" {
		return nil
	}
	return startTunnel(ctx, runtime)
}
