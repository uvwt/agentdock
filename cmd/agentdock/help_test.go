package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestHelpWritesUsageToStdoutAndExitsZero 钉住所有 --help 的统一契约：
// 退出码 0、内容写 stdout、stderr 为空、中文“用法：”、没有 flag 包默认噪音。
func TestHelpWritesUsageToStdoutAndExitsZero(t *testing.T) {
	cases := [][]string{
		{"--help"},
		{"-h"},
		{"install", "--help"},
		{"install", "inspect", "--help"},
		{"install", "abandon", "--help"},
		{"install", "commit", "--help"},
		{"uninstall", "--help"},
		{"skill", "--help"},
		{"skill", "bootstrap", "--help"},
		{"nexus", "--help"},
		{"nexus", "pair", "--help"},
		{"nexus", "status", "--help"},
		{"service", "--help"},
		{"service", "status", "--help"},
		{"tunnel", "--help"},
		{"tunnel", "status", "--help"},
		{"update", "--help"},
		{"version", "--help"},
		{"component", "--help"},
		{"component", "status", "--help"},
		{"config", "--help"},
		{"config", "update", "--help"},
	}
	for _, args := range cases {
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		if err := run(context.Background(), args, stdout, stderr); err != nil {
			t.Fatalf("%v：--help 不应返回错误（退出码必须为 0），实际 %v", args, err)
		}
		if stdout.Len() == 0 {
			t.Fatalf("%v：帮助必须写 stdout，实际 stdout 为空", args)
		}
		if stderr.Len() != 0 {
			t.Fatalf("%v：帮助不应写 stderr，实际 stderr = %q", args, stderr.String())
		}
		if !strings.Contains(stdout.String(), "用法：") {
			t.Fatalf("%v：帮助缺少中文“用法：”段：%q", args, stdout.String())
		}
		if strings.Contains(stdout.String(), "flag: help requested") || strings.Contains(stdout.String(), "Usage of ") {
			t.Fatalf("%v：帮助残留 Go flag 默认噪音：%q", args, stdout.String())
		}
	}
}

// TestRootHelpDocumentsBothDashStyles 钉住顶层与子命令两套横线风格都写在帮助里，
// 且顶层服务参数按真实的单横线展示。
func TestRootHelpDocumentsBothDashStyles(t *testing.T) {
	stdout := &bytes.Buffer{}
	if err := run(context.Background(), []string{"--help"}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("agentdock --help: %v", err)
	}
	text := stdout.String()
	for _, want := range []string{
		"顶层服务参数（单横线）",
		"\n  -host ",
		"\n  -port ",
		"\n  -stdio ",
		"可选浏览器参数（顶层单横线，默认不开启）",
		"\n  -browser-enabled ",
		"\n  -browser-reuse-existing-cdp ",
		"子命令参数是双横线",
		"AGENTDOCK_RUNTIME_ROOT",
		"agentdock uninstall --purge",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("顶层帮助缺少 %q：\n%s", want, text)
		}
	}
	if strings.Contains(text, "\n  --host ") {
		t.Fatalf("顶层帮助把单横线参数写成了双横线：\n%s", text)
	}
}

// TestUninstallHelpUsesChineseUsageAndSplitsAdvancedFlags 钉住 uninstall 帮助：
// 中文“用法：”、双横线列表、高级/内部参数单独成段、不再出现 Go 默认 Usage 头。
func TestUninstallHelpUsesChineseUsageAndSplitsAdvancedFlags(t *testing.T) {
	stdout := &bytes.Buffer{}
	if err := run(context.Background(), []string{"uninstall", "--help"}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("uninstall --help: %v", err)
	}
	text := stdout.String()
	for _, want := range []string{
		"用法：",
		"\n  --purge ",
		"\n  --purge-data ",
		"\n  --purge-config ",
		"\n  --install-root ",
		"\n  --runtime-root ",
		helpAdvancedGroup,
		"\n  --agentdock-home ",
		"\n  --launch-agents-dir ",
		"\n  --task-name ",
		"\n  --defer-commit ",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("uninstall 帮助缺少 %q：\n%s", want, text)
		}
	}
	for _, banned := range []string{"Usage of agentdock uninstall", "flag: help requested", "\n  -install-root "} {
		if strings.Contains(text, banned) {
			t.Fatalf("uninstall 帮助仍包含 %q：\n%s", banned, text)
		}
	}
}

// TestInstallHelpMovesInstallerFlagsToAdvancedSection 钉住安装脚本专用参数被降级展示，
// 且 --runtime-root 的取值规则写清楚（install 不读 AGENTDOCK_RUNTIME_ROOT）。
func TestInstallHelpMovesInstallerFlagsToAdvancedSection(t *testing.T) {
	stdout := &bytes.Buffer{}
	if err := run(context.Background(), []string{"install", "--help"}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("install --help: %v", err)
	}
	text := stdout.String()
	mainSection := text
	if index := strings.Index(text, helpAdvancedGroup); index >= 0 {
		mainSection = text[:index]
	}
	for _, want := range []string{
		"\n  --install-root ",
		"\n  --payload-dir ",
		"\n  --tunnel-mode ",
		"agentdock install --engine-ready",
	} {
		if !strings.Contains(mainSection, want) {
			t.Fatalf("install 主用法缺少 %q：\n%s", want, text)
		}
	}
	for _, advanced := range []string{
		"\n  --launch-agents-dir ",
		"\n  --systemd-dir ",
		"\n  --openrc-dir ",
		"\n  --task-name ",
		"\n  --service-manager ",
		"\n  --defer-commit ",
	} {
		if strings.Contains(mainSection, advanced) {
			t.Fatalf("install 主用法里仍摆着内部参数 %q：\n%s", advanced, text)
		}
		if !strings.Contains(text, advanced) {
			t.Fatalf("install 高级参数段缺少 %q：\n%s", advanced, text)
		}
	}
	if !strings.Contains(text, "不读取 AGENTDOCK_RUNTIME_ROOT") {
		t.Fatalf("install 帮助缺少 --runtime-root 取值说明：\n%s", text)
	}
}

// TestNexusHelpHasNoStrayBracket 钉住 nexus 帮助末尾多余的 “>” 拼串错字已修掉。
func TestNexusHelpHasNoStrayBracket(t *testing.T) {
	stdout := &bytes.Buffer{}
	if err := run(context.Background(), []string{"nexus", "--help"}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("nexus --help: %v", err)
	}
	text := stdout.String()
	if strings.Contains(text, ">>") || strings.Contains(text, "]>\n") {
		t.Fatalf("nexus 帮助仍有拼串错字：\n%s", text)
	}
	if !strings.Contains(text, "运行配置目录优先级：--runtime-root > AGENTDOCK_RUNTIME_ROOT > 平台默认目录") {
		t.Fatalf("nexus 帮助缺少 --runtime-root 优先级说明：\n%s", text)
	}
}

// TestInstallHelpHasNoDuplicateOrConflictingEntries 钉住帮助渲染不重复、不冲突：
// 同一参数名只出现一次，且没有把不存在的 --reconfigure 之类参数带回来。
func TestInstallHelpHasNoDuplicateOrConflictingEntries(t *testing.T) {
	stdout := &bytes.Buffer{}
	if err := run(context.Background(), []string{"install", "--help"}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("install --help: %v", err)
	}
	seen := make(map[string]int, 40)
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "-") {
			continue
		}
		name := strings.SplitN(line, " ", 2)[0]
		seen[name]++
		if seen[name] > 1 {
			t.Fatalf("安装帮助里参数 %s 重复出现 %d 次：\n%s", name, seen[name], stdout.String())
		}
	}
	if strings.Contains(stdout.String(), "--reconfigure") {
		t.Fatalf("安装帮助里出现了不存在的参数 --reconfigure：\n%s", stdout.String())
	}
}
