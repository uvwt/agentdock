package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/uvwt/agentdock/internal/installer"
)

func runInstallCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "--engine-ready" {
		// 脚本用这段固定输出判断“这是真正的 Go Engine”，避免测试替身或旧 binary 的 `exit 0` 误触发。
		fmt.Fprintln(stdout, "agentdock-installer-engine")
		return nil
	}
	if len(args) > 0 && args[0] == "inspect" {
		return runInstallInspect(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "abandon" {
		return runInstallAbandon(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "commit" {
		return runInstallCommit(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "prepare-windows-legacy" {
		return runInstallPrepareWindowsLegacy(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "detach-engine" {
		return runInstallDetachEngine(ctx, args[1:], stdout, stderr)
	}

	flags := newCommandFlagSet("agentdock install", stderr)

	var request installer.Request
	repair := flags.Bool("repair", false, "修复已有安装")
	flags.StringVar(&request.InstallRoot, "install-root", "", "安装根目录")
	flags.StringVar(&request.RuntimeRoot, "runtime-root", "", "运行配置目录，默认与 install-root 相同")
	flags.StringVar(&request.PayloadDir, "payload-dir", "", "已解压的 Release 载荷目录")
	flags.StringVar(&request.BinaryPath, "binary", "", "已就位的 agentdock 二进制")
	flags.StringVar(&request.SkillBundle, "skill-bundle", "", "核心 Skill Bundle 目录")
	flags.StringVar(&request.Version, "version", "", "目标版本")
	flags.StringVar(&request.Channel, "channel", "official", "安装通道")
	// host/port 默认必须是“未指定”，不能写成 127.0.0.1:8765。
	// 否则 update/repair 省略这两个标志时会把用户已有监听地址覆盖掉。
	flags.StringVar(&request.Host, "host", "", "监听地址；省略则保留已有值")
	flags.IntVar(&request.Port, "port", 0, "监听端口；省略则保留已有值")
	flags.StringVar(&request.LogLevel, "log-level", "", "日志级别；省略则保留已有值")
	flags.StringVar(&request.TunnelMode, "tunnel-mode", "", "Tunnel 模式：none、quick 或 named；省略则保留已有值")
	flags.StringVar(&request.ServerURL, "server-url", "", "Named Tunnel HTTPS Origin")
	flags.StringVar(&request.TunnelToken, "tunnel-token", "", "Cloudflare Tunnel Token")
	flags.StringVar(&request.TunnelTokenFile, "token-file", "", "Tunnel Token 文件")
	flags.StringVar(&request.LiveBinary, "live-binary", "", "生产二进制最终路径；macOS CLI 为 ~/.local/bin/agentdock")
	flags.StringVar(&request.CloudflaredPath, "cloudflared", "", "cloudflared 路径")
	flags.StringVar(&request.ServiceName, "service-name", "agentdock", "服务名")
	flags.StringVar(&request.ServiceUser, "service-user", "", "服务用户")
	flags.StringVar(&request.ServiceGroup, "service-group", "", "服务组")
	flags.StringVar(&request.ServiceManager, "service-manager", "auto", "systemd、openrc、none 或 auto")
	flags.StringVar(&request.DataDir, "data-dir", "", "数据目录")
	flags.StringVar(&request.SystemdDir, "systemd-dir", "", "systemd unit 目录")
	flags.StringVar(&request.OpenRCDir, "openrc-dir", "", "OpenRC 脚本目录")
	flags.StringVar(&request.LaunchAgentsDir, "launch-agents-dir", "", "LaunchAgents 目录")
	authToken := flags.String("auth-token", "", "Bearer Token；省略则保留已有值，首次安装才生成")
	oauthPassword := flags.String("oauth-password", "", "OAuth 密码；省略则保留已有值")
	oauthSecret := flags.String("oauth-token-secret", "", "OAuth 签名密钥；省略则保留已有值")
	rotateOAuth := flags.Bool("rotate-oauth", false, "强制轮换 OAuth 密码和签名密钥")
	flags.StringVar(&request.PrivilegeMode, "privilege-mode", "", "Windows privilege mode")
	flags.StringVar(&request.AgentDockHome, "agentdock-home", "", "AGENTDOCK_HOME")
	flags.StringVar(&request.AgentDockDefaultDir, "agentdock-default-dir", "", "AGENTDOCK_DEFAULT_DIR")
	flags.StringVar(&request.TaskName, "task-name", "", "Windows Scheduled Task 名称")
	flags.StringVar(&request.StartupValueName, "startup-value-name", "", "Windows Core Run 名称")
	flags.StringVar(&request.TrayStartupValueName, "tray-startup-value-name", "", "Windows Tray Run 名称")
	flags.StringVar(&request.CloudflaredStartupValueName, "cloudflared-startup-value-name", "", "Windows Tunnel Run 名称")
	noStart := flags.Bool("no-start", false, "只写入布局，不启动服务")
	skipHealth := flags.Bool("skip-health", false, "跳过 health-check")
	skipSkills := flags.Bool("skip-skills", false, "跳过 Skill bootstrap")
	registerService := flags.Bool("register-service", false, "写入 LaunchAgent 或系统服务")
	deferCommit := flags.Bool("defer-commit", false, "完成 verify 后停在 trial，由调用方再执行 install commit")
	if wantsHelp(args) || (len(args) > 0 && args[0] == "help") {
		writeInstallCommandHelp(stdout, flags)
		return nil
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("未知参数：%s", flags.Arg(0))
	}
	if *repair {
		request.Action = installer.ActionRepair
	}
	specified := map[string]bool{}
	flags.Visit(func(flag *flag.Flag) { specified[flag.Name] = true })
	if specified["auth-token"] {
		request.AuthToken = installer.Specified(*authToken)
	}
	if specified["oauth-password"] {
		request.OAuthPassword = installer.Specified(*oauthPassword)
	}
	if specified["oauth-token-secret"] {
		request.OAuthTokenSecret = installer.Specified(*oauthSecret)
	}
	// Secrets 支持环境变量回退：Linux wrapper 以 root 执行 Engine 时通过 env
	// 传给子进程，避免 token/密码进入进程 argv（/proc cmdline 对同机用户可见）。
	if !specified["auth-token"] {
		if value := strings.TrimSpace(os.Getenv("AGENTDOCK_AUTH_TOKEN")); value != "" {
			request.AuthToken = installer.Specified(value)
		}
	}
	if !specified["tunnel-token"] && request.TunnelTokenFile == "" {
		if value := strings.TrimSpace(os.Getenv("AGENTDOCK_CLOUDFLARE_TUNNEL_TOKEN")); value != "" {
			request.TunnelToken = value
		}
	}
	if !specified["oauth-password"] {
		if value := strings.TrimSpace(os.Getenv("AGENTDOCK_OAUTH_PASSWORD")); value != "" {
			request.OAuthPassword = installer.Specified(value)
		}
	}
	if !specified["oauth-token-secret"] {
		if value := strings.TrimSpace(os.Getenv("AGENTDOCK_OAUTH_TOKEN_SECRET")); value != "" {
			request.OAuthTokenSecret = installer.Specified(value)
		}
	}
	request.RotateOAuth = *rotateOAuth
	request.StartService = !*noStart
	request.SkipHealth = *skipHealth
	request.SkipSkills = *skipSkills
	request.RegisterService = *registerService
	request.DeferCommit = *deferCommit
	if dir := strings.TrimSpace(os.Getenv("AGENTDOCK_SYSTEMD_DIR")); request.SystemdDir == "" && dir != "" {
		request.SystemdDir = dir
	}
	if dir := strings.TrimSpace(os.Getenv("AGENTDOCK_OPENRC_DIR")); request.OpenRCDir == "" && dir != "" {
		request.OpenRCDir = dir
	}

	result, err := installer.Engine{}.Run(ctx, request)
	if err != nil {
		if result.TransactionID != "" {
			_ = json.NewEncoder(stdout).Encode(result)
		}
		return err
	}
	return json.NewEncoder(stdout).Encode(result)
}

func runUninstallCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	request, handled, err := parseUninstallCommand(args, stdout, stderr)
	if handled || err != nil {
		return err
	}
	result, err := installer.Engine{}.Run(ctx, request)
	if err != nil {
		if result.TransactionID != "" {
			_ = json.NewEncoder(stdout).Encode(result)
		}
		return err
	}
	return json.NewEncoder(stdout).Encode(result)
}

// parseUninstallCommand 解析 uninstall 参数。
// --purge 是给人用的入口：目录从上次安装落盘的状态里补全；读不到、或多份状态
// 有歧义时直接报错并要求显式传参，绝不按“看起来像”的默认目录猜测删除目标。
func parseUninstallCommand(args []string, stdout, stderr io.Writer) (installer.Request, bool, error) {
	flags := newCommandFlagSet("agentdock uninstall", stderr)
	var request installer.Request
	request.Action = installer.ActionUninstall
	flags.StringVar(&request.InstallRoot, "install-root", "", "安装根目录")
	flags.StringVar(&request.RuntimeRoot, "runtime-root", "", "运行配置目录，省略时等于 install-root")
	flags.StringVar(&request.ServiceName, "service-name", "agentdock", "服务名")
	flags.StringVar(&request.ServiceManager, "service-manager", "auto", "服务管理器：systemd、openrc、none 或 auto")
	flags.StringVar(&request.SystemdDir, "systemd-dir", "", "systemd unit 目录")
	flags.StringVar(&request.OpenRCDir, "openrc-dir", "", "OpenRC 脚本目录")
	flags.StringVar(&request.LaunchAgentsDir, "launch-agents-dir", "", "LaunchAgents 目录")
	flags.StringVar(&request.AgentDockHome, "agentdock-home", "", "要删除的 AGENTDOCK_HOME；--purge 时从安装状态读取")
	flags.StringVar(&request.AgentDockDefaultDir, "agentdock-default-dir", "", "要删除的默认工作目录；--purge 时从安装状态读取")
	flags.StringVar(&request.TaskName, "task-name", "", "Windows Scheduled Task 名称")
	purgeConfig := flags.Bool("purge-config", false, "只删程序与配置，保留数据目录")
	purgeData := flags.Bool("purge-data", false, "删除程序、配置和数据（四个目录必须显式传入）")
	purge := flags.Bool("purge", false, "彻底卸载：等价于 --purge-data，但目录从上次安装落盘的状态读取")
	deferCommit := flags.Bool("defer-commit", false, "停在 trial；OS adapter 完成 Task/Registry 后再 install commit。Engine committed 不是整个产品已卸载")
	if wantsHelp(args) || (len(args) > 0 && args[0] == "help") {
		writeUninstallCommandHelp(stdout, flags)
		return installer.Request{}, true, nil
	}
	if err := flags.Parse(args); err != nil {
		return installer.Request{}, false, err
	}
	if flags.NArg() != 0 {
		return installer.Request{}, false, uninstallCommandUsageError()
	}
	request.PurgeConfig = *purgeConfig
	request.PurgeData = *purgeData
	request.DeferCommit = *deferCommit
	if *purgeData {
		request.PurgeConfig = true
	}
	if *purge {
		// --purge 只做补全：显式传入的目录仍然优先，缺的才从安装状态里取。
		request.PurgeData = true
		request.PurgeConfig = true
		if err := completeUninstallTargetsFromState(&request); err != nil {
			return installer.Request{}, false, err
		}
	}
	if strings.TrimSpace(request.InstallRoot) == "" {
		return installer.Request{}, false, uninstallCommandUsageError()
	}
	return request, false, nil
}

// completeUninstallTargetsFromState 用落盘的安装状态补全 --purge 缺的目录。
func completeUninstallTargetsFromState(request *installer.Request) error {
	stateRoot := strings.TrimSpace(request.InstallRoot)
	if stateRoot == "" {
		executable, err := os.Executable()
		if err != nil {
			return fmt.Errorf("无法定位当前 agentdock 可执行文件，读不到安装状态：%w；请显式传 --install-root <目录>", err)
		}
		stateRoot, err = installer.DiscoverUninstallStateRoot(installer.UninstallStateCandidates(executable))
		if err != nil {
			return err
		}
	}
	targets, err := installer.ResolveUninstallTargets(stateRoot)
	if err != nil {
		return err
	}
	if explicit := strings.TrimSpace(request.InstallRoot); explicit != "" && !installer.SameInstallPath(explicit, targets.InstallRoot) {
		return fmt.Errorf("--install-root %s 与安装状态记录的 %s 不一致；请按安装时的目录执行，或完整传四个目录参数", explicit, targets.InstallRoot)
	}
	if strings.TrimSpace(request.InstallRoot) == "" {
		request.InstallRoot = targets.InstallRoot
	}
	if strings.TrimSpace(request.RuntimeRoot) == "" {
		request.RuntimeRoot = targets.RuntimeRoot
	}
	if strings.TrimSpace(request.AgentDockHome) == "" {
		request.AgentDockHome = targets.AgentDockHome
	}
	if strings.TrimSpace(request.AgentDockDefaultDir) == "" {
		request.AgentDockDefaultDir = targets.AgentDockDefaultDir
	}
	return nil
}

func uninstallCommandUsageError() error {
	return errors.New("用法：agentdock uninstall --purge（或 agentdock uninstall --install-root <目录> [--purge-config|--purge-data]）；运行 agentdock uninstall --help 查看完整参数")
}

func runInstallInspect(args []string, stdout, stderr io.Writer) error {
	flags := newCommandFlagSet("agentdock install inspect", stderr)
	stateRoot := flags.String("state-root", "", "安装状态目录")
	requireCommitted := flags.Bool("require-committed", false, "要求事务已提交")
	requireVersion := flags.String("require-version", "", "要求已安装版本")
	if wantsHelp(args) {
		writeCommandHelp(stdout, []string{
			"agentdock install inspect --state-root <目录> [--require-committed] [--require-version <版本>]",
		}, flags, []helpFlagGroup{{title: helpMainGroup, names: []string{"state-root", "require-committed", "require-version"}}}, map[string]string{"state-root": "<目录>", "require-version": "<版本>"},
			"以 JSON 输出安装事务与结果视图，供安装脚本和 E2E 断言使用。",
		)
		return nil
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*stateRoot) == "" {
		return errors.New("用法：agentdock install inspect --state-root <目录> [--require-committed] [--require-version <版本>]")
	}
	inspection, err := installer.Inspect(*stateRoot)
	if err != nil {
		return err
	}
	if *requireCommitted || strings.TrimSpace(*requireVersion) != "" {
		if err := installer.AssertCommitted(inspection, *requireVersion); err != nil {
			return err
		}
		if err := installer.AssertManifestPresent(inspection); err != nil {
			return err
		}
	}
	return json.NewEncoder(stdout).Encode(inspection)
}

func runInstallAbandon(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCommandFlagSet("agentdock install abandon", stderr)
	var request installer.Request
	request.Action = installer.ActionAbandon
	flags.StringVar(&request.InstallRoot, "install-root", "", "安装根目录")
	flags.StringVar(&request.RuntimeRoot, "runtime-root", "", "运行配置目录")
	flags.StringVar(&request.TransactionID, "transaction-id", "", "要撤销的 install 事务 ID")
	rollbackFailed := flags.Bool("rollback-failed", false, "OS adapter 回滚失败，写入 failed/external_rollback_failed 并阻断后续自动 install")
	if wantsHelp(args) {
		writeCommandHelp(stdout, []string{
			"agentdock install abandon --install-root <目录> [--transaction-id <ID>] [--rollback-failed]",
		}, flags, []helpFlagGroup{{title: helpMainGroup, names: []string{"install-root", "transaction-id", "rollback-failed"}}}, map[string]string{"install-root": "<目录>", "transaction-id": "<ID>"},
			"--rollback-failed 由 OS adapter 在回滚失败时使用，会把事务写成 failed/external_rollback_failed 并阻断后续自动 install。",
		)
		return nil
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(request.InstallRoot) == "" {
		return errors.New("用法：agentdock install abandon --install-root <目录> [--transaction-id <ID>] [--rollback-failed]")
	}
	request.RollbackFailed = *rollbackFailed
	result, err := installer.Engine{}.Run(ctx, request)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(result)
}

func runInstallCommit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCommandFlagSet("agentdock install commit", stderr)
	var request installer.Request
	request.Action = installer.ActionCommit
	flags.StringVar(&request.InstallRoot, "install-root", "", "安装根目录")
	flags.StringVar(&request.RuntimeRoot, "runtime-root", "", "运行配置目录")
	flags.StringVar(&request.TransactionID, "transaction-id", "", "要提交的 install 事务 ID")
	flags.BoolVar(&request.MarkHealthy, "healthy", false, "OS adapter 已完成健康检查；提交时把 Result 标记为 healthy")
	if wantsHelp(args) {
		writeCommandHelp(stdout, []string{
			"agentdock install commit --install-root <目录> [--transaction-id <ID>] [--healthy]",
		}, flags, []helpFlagGroup{{title: helpMainGroup, names: []string{"install-root", "transaction-id", "healthy"}}}, map[string]string{"install-root": "<目录>", "transaction-id": "<ID>"},
			"--healthy 由 OS adapter 在完成健康检查后传入，提交时把结果标记为 healthy。",
		)
		return nil
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(request.InstallRoot) == "" {
		return errors.New("用法：agentdock install commit --install-root <目录> [--transaction-id <ID>] [--healthy]")
	}
	result, err := installer.Engine{}.Run(ctx, request)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(result)
}

// writeInstallCommandHelp 输出 install 子命令帮助。
// 主用法只保留安装/修复/事务收尾这些真正会被调用的入口；
// 服务与 OS 适配层专用参数统一挪到“高级/内部参数”，但参数名一个都不改。
func writeInstallCommandHelp(w io.Writer, flags *flag.FlagSet) {
	usage := []string{
		"agentdock install --install-root <目录> [--payload-dir <目录>|--binary <文件>]",
		"agentdock install --repair --install-root <目录>",
		"agentdock install --engine-ready",
		"agentdock install inspect --state-root <目录> [--require-committed] [--require-version <版本>]",
		"agentdock install abandon --install-root <目录> [--transaction-id <ID>] [--rollback-failed]",
		"agentdock install commit --install-root <目录> [--transaction-id <ID>] [--healthy]",
		"agentdock install prepare-windows-legacy --install-root <目录> --legacy-version <版本> --legacy-core <文件> --legacy-tray <文件> --payload-dir <目录>",
		"agentdock install detach-engine --output <临时文件>",
	}
	groups := []helpFlagGroup{
		{
			title: "安装参数",
			names: []string{
				"install-root", "runtime-root", "repair",
				"payload-dir", "binary", "version", "channel",
				"host", "port", "log-level",
				"tunnel-mode", "server-url", "tunnel-token", "token-file",
				"auth-token", "oauth-password", "oauth-token-secret", "rotate-oauth",
			},
		},
		{
			title: helpAdvancedGroup,
			names: []string{
				"skill-bundle", "data-dir", "live-binary", "cloudflared",
				"agentdock-home", "agentdock-default-dir",
				"service-name", "service-user", "service-group", "service-manager",
				"systemd-dir", "openrc-dir", "launch-agents-dir",
				"task-name", "startup-value-name", "tray-startup-value-name", "cloudflared-startup-value-name",
				"privilege-mode", "no-start", "register-service", "skip-health", "skip-skills", "defer-commit",
			},
		},
	}
	placeholders := map[string]string{
		"install-root":                   "<目录>",
		"runtime-root":                   "<目录>",
		"payload-dir":                    "<目录>",
		"binary":                         "<文件>",
		"version":                        "<版本>",
		"channel":                        "<通道>",
		"host":                           "<地址>",
		"port":                           "<端口>",
		"log-level":                      "<级别>",
		"tunnel-mode":                    "<none|quick|named>",
		"server-url":                     "<URL>",
		"tunnel-token":                   "<Token>",
		"token-file":                     "<文件>",
		"auth-token":                     "<Token>",
		"oauth-password":                 "<密码>",
		"oauth-token-secret":             "<密钥>",
		"skill-bundle":                   "<目录>",
		"data-dir":                       "<目录>",
		"live-binary":                    "<文件>",
		"cloudflared":                    "<文件>",
		"agentdock-home":                 "<目录>",
		"agentdock-default-dir":          "<目录>",
		"service-name":                   "<名称>",
		"service-user":                   "<用户>",
		"service-group":                  "<组>",
		"service-manager":                "<systemd|openrc|none|auto>",
		"systemd-dir":                    "<目录>",
		"openrc-dir":                     "<目录>",
		"launch-agents-dir":              "<目录>",
		"task-name":                      "<名称>",
		"startup-value-name":             "<名称>",
		"tray-startup-value-name":        "<名称>",
		"cloudflared-startup-value-name": "<名称>",
		"privilege-mode":                 "<模式>",
	}
	writeCommandHelp(w, usage, flags, groups, placeholders,
		"安装/修复/事务收尾都由安装脚本调用；--engine-ready 只用来确认这是真正的 Go Engine。",
		"运行配置目录：省略 --runtime-root 时直接等于 --install-root（install 不读取 AGENTDOCK_RUNTIME_ROOT）。",
		"高级/内部参数由安装脚本与 OS 适配层传入，参数名保持不变；--rollback-failed 表示 OS adapter 回滚失败，写入 failed/external_rollback_failed 并阻断后续自动 install。",
	)
}

// writeUninstallCommandHelp 输出 uninstall 子命令帮助。
func writeUninstallCommandHelp(w io.Writer, flags *flag.FlagSet) {
	usage := []string{
		"agentdock uninstall --purge",
		"agentdock uninstall --install-root <目录> [--purge-config|--purge-data] [--agentdock-home <目录>] [--agentdock-default-dir <目录>] [--defer-commit]",
	}
	groups := []helpFlagGroup{
		{
			title: "卸载参数",
			names: []string{"purge", "purge-data", "purge-config", "install-root", "runtime-root"},
		},
		{
			title: helpAdvancedGroup,
			names: []string{
				"agentdock-home", "agentdock-default-dir",
				"service-name", "service-manager", "systemd-dir", "openrc-dir", "launch-agents-dir",
				"task-name", "defer-commit",
			},
		},
	}
	placeholders := map[string]string{
		"install-root":          "<目录>",
		"runtime-root":          "<目录>",
		"agentdock-home":        "<目录>",
		"agentdock-default-dir": "<目录>",
		"service-name":          "<名称>",
		"service-manager":       "<systemd|openrc|none|auto>",
		"systemd-dir":           "<目录>",
		"openrc-dir":            "<目录>",
		"launch-agents-dir":     "<目录>",
		"task-name":             "<名称>",
	}
	writeCommandHelp(w, usage, flags, groups, placeholders,
		"最常用的是 agentdock uninstall --purge：安装目录、运行目录、AGENTDOCK_HOME 与默认工作目录全部从上次安装落盘的状态读取，不需要手传。",
		"读不到安装状态、或存在多份安装状态时直接报错并要求显式传参，不会猜测删除路径。",
		"安全边界不变：仍拒绝系统顶层目录、整个 HOME 与符号链接目标，递归删除目标继续走同一套校验。",
		"高级/内部参数由 install.sh、install.ps1 与 OS 适配层使用，参数名保持不变。",
	)
}
