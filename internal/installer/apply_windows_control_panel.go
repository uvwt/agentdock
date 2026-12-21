package installer

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/uvwt/agentdock/internal/fs/atomicfile"
)

const windowsControlPanelSettingsFile = "control-panel-settings.json"

// defaultWindowsInstallPort 与 Core 配置里 AGENTDOCK_PORT 的默认值保持一致。
const defaultWindowsInstallPort = 8765

// resolveWindowsInstallPort 决定本次 Windows 安装实际落盘并用于健康探测的监听端口。
//
// 顺序必须与 Core 启动一致（desktopruntime.platformPrepareCoreEnvironment 用面板设置
// 覆盖 runtime.json）：显式请求 → 控制面板设置 → 已有清单 → 默认 8765。
// 少任何一层都会让"安装器写下的端口"和"Core 真正监听的端口"分叉，
// 升级时表现为健康检查失败、回滚也失败。
func resolveWindowsInstallPort(requested int, installRoot string, manifestPort int) int {
	if requested >= 1 && requested <= 65535 {
		return requested
	}
	if port := readWindowsControlPanelPort(installRoot); port != 0 {
		return port
	}
	if manifestPort >= 1 && manifestPort <= 65535 {
		return manifestPort
	}
	return defaultWindowsInstallPort
}

// readWindowsControlPanelPort 返回控制面板设置里保存的监听端口。
//
// 桌面端启动 Core 时用这份设置覆盖 runtime.json（见 desktopruntime 的
// platformPrepareCoreEnvironment），所以面板才是自定义端口的最终真源。
// 文件缺失、内容损坏或端口越界都返回 0：调用方回退到清单端口，
// 不能把脏值带进健康探测，否则会把一个配置问题放大成回滚失败。
func readWindowsControlPanelPort(installRoot string) int {
	if installRoot == "" {
		return 0
	}
	data, err := os.ReadFile(filepath.Join(installRoot, windowsControlPanelSettingsFile))
	if err != nil {
		return 0
	}
	var settings struct {
		Port int `json:"port"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return 0
	}
	if settings.Port < 1 || settings.Port > 65535 {
		return 0
	}
	return settings.Port
}

// syncWindowsControlPanelPort 让面板设置与本次安装写入 runtime.json 的端口保持一致。
//
// 只改清单会留下分叉：显式 --port 换端口后 Core 仍按面板里的旧端口启动，
// 安装器却去敲门清单里的新端口，健康检查和回滚都会判定失败。
// 这里只覆盖 port 一个字段，其它设置（日志级别、ACP Profile 等）原样保留；
// 面板文件本身在安装脚本的事务备份清单内，回滚可以恢复原值。
func syncWindowsControlPanelPort(installRoot string, port int) error {
	if installRoot == "" || port == 0 {
		return nil
	}
	path := filepath.Join(installRoot, windowsControlPanelSettingsFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// 全新安装不创建面板文件：桌面端第一次读取时用清单端口初始化它。
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取控制面板设置失败: %w", err)
	}

	var values map[string]json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("解析控制面板设置失败: %w", err)
	}
	raw, hasPort := values["port"]
	current := 0
	if hasPort {
		_ = json.Unmarshal(raw, &current)
	}
	if hasPort && current == port {
		return nil
	}
	if !hasPort && port == defaultWindowsInstallPort {
		// 面板没写端口时 Core 用默认端口，与清单一致，不必往用户配置里补字段。
		return nil
	}
	encoded, err := json.Marshal(port)
	if err != nil {
		return fmt.Errorf("编码控制面板端口失败: %w", err)
	}
	values["port"] = encoded
	updated, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化控制面板设置失败: %w", err)
	}
	if err := atomicfile.Write(path, updated, 0o600); err != nil {
		return fmt.Errorf("写入控制面板设置失败: %w", err)
	}
	return nil
}
