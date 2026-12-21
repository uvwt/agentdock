package installer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeControlPanelSettings(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, windowsControlPanelSettingsFile), []byte(content), 0o600); err != nil {
		t.Fatalf("写入控制面板设置失败: %v", err)
	}
}

func readControlPanelSettings(t *testing.T, root string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, windowsControlPanelSettingsFile))
	if err != nil {
		t.Fatalf("读取控制面板设置失败: %v", err)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		t.Fatalf("解析控制面板设置失败: %v", err)
	}
	return values
}

// 复现 #285 的核心场景：面板里保存了 18765，清单却是默认 8765。
// 旧实现只看清单，会把 8765 当成有效端口并据此探测，从而在真实监听 18765 的机器上误判失败。
func TestResolveWindowsInstallPortPrefersControlPanelOverManifest(t *testing.T) {
	root := t.TempDir()
	writeControlPanelSettings(t, root, `{"port":18765,"log_level":"info"}`)

	if got := resolveWindowsInstallPort(0, root, 8765); got != 18765 {
		t.Fatalf("port=%d, want 18765（面板端口必须优先于清单端口）", got)
	}
}

func TestResolveWindowsInstallPortPrecedence(t *testing.T) {
	rootWithPanel := t.TempDir()
	writeControlPanelSettings(t, rootWithPanel, `{"port":18765,"log_level":"info"}`)
	rootWithoutPanel := t.TempDir()

	tests := []struct {
		name         string
		requested    int
		root         string
		manifestPort int
		want         int
	}{
		{"显式端口优先于面板与清单", 20000, rootWithPanel, 8765, 20000},
		{"省略时沿用面板端口", 0, rootWithPanel, 8765, 18765},
		{"无面板时沿用清单端口", 0, rootWithoutPanel, 18765, 18765},
		{"全新安装回退 8765", 0, rootWithoutPanel, 0, 8765},
		{"越界显式端口视为未指定", 70000, rootWithPanel, 0, 18765},
		{"负值显式端口视为未指定", -1, rootWithoutPanel, 18765, 18765},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := resolveWindowsInstallPort(test.requested, test.root, test.manifestPort); got != test.want {
				t.Fatalf("port=%d, want %d", got, test.want)
			}
		})
	}
}

func TestReadWindowsControlPanelPort(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    int
	}{
		{"正常自定义端口", `{"port":18767,"log_level":"info"}`, 18767},
		{"端口越界忽略", `{"port":70000}`, 0},
		{"端口为 0 忽略", `{"port":0}`, 0},
		{"缺少端口字段", `{"log_level":"info"}`, 0},
		{"内容损坏忽略", `{`, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeControlPanelSettings(t, root, test.content)
			if got := readWindowsControlPanelPort(root); got != test.want {
				t.Fatalf("port=%d, want %d", got, test.want)
			}
		})
	}
}

func TestReadWindowsControlPanelPortMissingFile(t *testing.T) {
	if got := readWindowsControlPanelPort(t.TempDir()); got != 0 {
		t.Fatalf("port=%d, want 0", got)
	}
	if got := readWindowsControlPanelPort(""); got != 0 {
		t.Fatalf("port=%d, want 0", got)
	}
}

// 显式换端口时必须把面板同步过去，否则 Core 仍按旧端口监听，而安装器按新端口探测。
func TestSyncWindowsControlPanelPortUpdatesPortAndKeepsOtherSettings(t *testing.T) {
	root := t.TempDir()
	writeControlPanelSettings(t, root, `{
  "port": 18765,
  "log_level": "debug",
  "acp_profiles": [{"id": "codex", "enabled": true}],
  "mcp_apps_mode": "compact"
}`)

	if err := syncWindowsControlPanelPort(root, 20000); err != nil {
		t.Fatalf("同步控制面板端口失败: %v", err)
	}

	values := readControlPanelSettings(t, root)
	var port int
	if err := json.Unmarshal(values["port"], &port); err != nil {
		t.Fatalf("解析端口失败: %v", err)
	}
	if port != 20000 {
		t.Fatalf("port=%d, want 20000", port)
	}
	var logLevel string
	if err := json.Unmarshal(values["log_level"], &logLevel); err != nil {
		t.Fatalf("解析日志级别失败: %v", err)
	}
	if logLevel != "debug" {
		t.Fatalf("log_level=%q, want debug（其它设置必须原样保留）", logLevel)
	}
	if _, ok := values["acp_profiles"]; !ok {
		t.Fatal("acp_profiles 不能丢失")
	}
	var mode string
	if err := json.Unmarshal(values["mcp_apps_mode"], &mode); err != nil {
		t.Fatalf("解析聊天卡片模式失败: %v", err)
	}
	if mode != "compact" {
		t.Fatalf("mcp_apps_mode=%q, want compact", mode)
	}
}

func TestSyncWindowsControlPanelPortSkipsWhenNotNeeded(t *testing.T) {
	// 全新安装不创建面板文件：桌面端第一次读取时用清单端口初始化。
	root := t.TempDir()
	if err := syncWindowsControlPanelPort(root, 18765); err != nil {
		t.Fatalf("缺失面板文件时不应报错: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, windowsControlPanelSettingsFile)); !os.IsNotExist(err) {
		t.Fatalf("全新安装不应创建控制面板设置文件: %v", err)
	}

	// 端口已经一致时保持文件原样，避免每次安装都重写用户设置。
	writeControlPanelSettings(t, root, `{"port":18765,"log_level":"debug"}`)
	before, err := os.ReadFile(filepath.Join(root, windowsControlPanelSettingsFile))
	if err != nil {
		t.Fatalf("读取控制面板设置失败: %v", err)
	}
	if err := syncWindowsControlPanelPort(root, 18765); err != nil {
		t.Fatalf("端口一致时不应报错: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, windowsControlPanelSettingsFile))
	if err != nil {
		t.Fatalf("读取控制面板设置失败: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("端口一致时文件不应被重写:\nbefore=%s\nafter=%s", before, after)
	}

	// 面板没有 port 字段、清单就是默认端口：不要往用户配置里补字段。
	writeControlPanelSettings(t, root, `{"log_level":"debug"}`)
	noPortBefore, err := os.ReadFile(filepath.Join(root, windowsControlPanelSettingsFile))
	if err != nil {
		t.Fatalf("读取控制面板设置失败: %v", err)
	}
	if err := syncWindowsControlPanelPort(root, defaultWindowsInstallPort); err != nil {
		t.Fatalf("默认端口不应触发写入: %v", err)
	}
	noPortAfter, err := os.ReadFile(filepath.Join(root, windowsControlPanelSettingsFile))
	if err != nil {
		t.Fatalf("读取控制面板设置失败: %v", err)
	}
	if string(noPortBefore) != string(noPortAfter) {
		t.Fatalf("面板缺省端口且清单为默认值时不应补字段:\nbefore=%s\nafter=%s", noPortBefore, noPortAfter)
	}

	// 面板缺 port 字段而清单是自定义端口时必须落盘，否则 Core 会退回默认端口。
	writeControlPanelSettings(t, root, `{"log_level":"debug"}`)
	if err := syncWindowsControlPanelPort(root, 18765); err != nil {
		t.Fatalf("自定义端口同步失败: %v", err)
	}
	values := readControlPanelSettings(t, root)
	var port int
	if err := json.Unmarshal(values["port"], &port); err != nil {
		t.Fatalf("解析端口失败: %v", err)
	}
	if port != 18765 {
		t.Fatalf("port=%d, want 18765（自定义端口必须写进面板）", port)
	}
}

// 面板内容损坏时宁可让安装失败，也不能按猜测的端口写入并掩盖问题。
func TestSyncWindowsControlPanelPortRejectsMalformedSettings(t *testing.T) {
	root := t.TempDir()
	writeControlPanelSettings(t, root, `{"port":`)
	if err := syncWindowsControlPanelPort(root, 18765); err == nil {
		t.Fatal("损坏的控制面板设置必须报错")
	}
}
